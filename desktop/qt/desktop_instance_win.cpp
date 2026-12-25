#include "desktop_instance_win.h"
#include <QCryptographicHash>
#include <QDeadlineTimer>
#include <QDir>
#include <QFileInfo>
#include <atomic>
#include <thread>
#include <utility>

namespace {
QString digest(const QString &s)
{
    return QString::fromLatin1(QCryptographicHash::hash(s.toUtf8(), QCryptographicHash::Sha256).toHex());
}
}

QString DesktopInstance::domain(const QString &stateDir, const QString &instanceKey)
{
    if (!instanceKey.isEmpty()) return "key:" + instanceKey;
    if (stateDir.isEmpty()) return "production";
    // Resolve junctions in the existing parent even before the bridge creates the directory.
    QFileInfo path(QDir(stateDir).absolutePath());
    QString suffix;
    while (!path.exists() && !path.isRoot()) {
        suffix.prepend("/" + path.fileName());
        path = QFileInfo(path.absolutePath());
    }
    auto base = path.canonicalFilePath();
    if (base.isEmpty()) base = path.absoluteFilePath();
    return "state:" + digest(QDir::cleanPath(base + suffix).toCaseFolded());
}

#ifdef Q_OS_WIN
#include <windows.h>
#include <sddl.h>

namespace {
struct Handle {
    HANDLE h = nullptr;
    explicit Handle(HANDLE value = nullptr) : h(value) {}
    Handle(const Handle &) = delete;
    ~Handle() { if (*this) CloseHandle(h); }
    explicit operator bool() const { return h && h != INVALID_HANDLE_VALUE; }
};

QString userSid(HANDLE process)
{
    Handle token;
    if (!OpenProcessToken(process, TOKEN_QUERY, &token.h)) return {};
    DWORD size = 0;
    GetTokenInformation(token.h, TokenUser, nullptr, 0, &size);
    QByteArray storage(size, Qt::Uninitialized);
    if (!GetTokenInformation(token.h, TokenUser, storage.data(), size, &size)) return {};
    LPWSTR sid = nullptr;
    if (!ConvertSidToStringSidW(reinterpret_cast<TOKEN_USER *>(storage.data())->User.Sid, &sid)) return {};
    const auto result = QString::fromWCharArray(sid);
    LocalFree(sid);
    return result;
}

struct Identity {
    QString sid = userSid(GetCurrentProcess());
    DWORD session = 0;
    bool matches(ULONG pid) const {
        Handle peer(OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, FALSE, pid));
        DWORD other = 0;
        return peer && ProcessIdToSessionId(pid, &other) && other == session && userSid(peer.h) == sid;
    }
};

// Keep all pipe waits off the GUI thread. A timed-out OVERLAPPED must finish
// cancellation before the backing buffers or its event can be destroyed.
struct Io {
    Handle event{CreateEventW(nullptr, TRUE, FALSE, nullptr)};
    HANDLE pipe, stop;
    OVERLAPPED ov{};
    Io(HANDLE pipe, HANDLE stop = nullptr) : pipe(pipe), stop(stop) {}
    template<class Start>
    int run(DWORD ms, Start start) {
        if (!event || !ms || (stop && WaitForSingleObject(stop, 0) == WAIT_OBJECT_0)) return -1;
        ov = {};
        ov.hEvent = event.h;
        ResetEvent(event.h);
        if (!start(&ov)) {
            const auto error = GetLastError();
            if (error == ERROR_PIPE_CONNECTED) return 0;
            if (error != ERROR_IO_PENDING) return -1;
            HANDLE waits[] = {event.h, stop};
            if (WaitForMultipleObjects(stop ? 2 : 1, waits, FALSE, ms) != WAIT_OBJECT_0) {
                CancelIoEx(pipe, &ov);
                DWORD ignored;
                GetOverlappedResult(pipe, &ov, &ignored, TRUE);
                return -1;
            }
        }
        DWORD n = 0;
        return GetOverlappedResult(pipe, &ov, &n, FALSE) ? int(n) : -1;
    }
    bool send(const QByteArray &bytes, DWORD ms) {
        return run(ms, [&](auto *op) { return WriteFile(pipe, bytes.data(), bytes.size(), nullptr, op); }) == bytes.size();
    }
    QByteArray receive(DWORD ms) {
        char buf[64];
        const int n = run(ms, [&](auto *op) { return ReadFile(pipe, buf, sizeof(buf), nullptr, op); });
        return n > 0 ? QByteArray(buf, n) : QByteArray{};
    }
};

QByteArray activateMessage(ULONG pid, bool automatic)
{
    return "v1 Activate " + QByteArray::number(quint64(pid)) + (automatic ? " auto" : " interactive");
}
}

struct DesktopInstance::Server {
    Identity identity;
    Handle mutex, pipe, stop{CreateEventW(nullptr, TRUE, FALSE, nullptr)};
    bool owner = false;
    std::atomic_bool closing{false};
    std::thread worker;
    ~Server() {
        closing = true;
        if (worker.joinable()) {
            SetEvent(stop.h);
            worker.join();
        }
        // Retire the endpoint before another owner can publish its pipe.
        if (pipe) CloseHandle(std::exchange(pipe.h, nullptr));
        if (owner) ReleaseMutex(mutex.h);
    }

    QByteArray dispatch(DesktopInstance *instance, bool automatic) {
        if (closing) return "shutting-down";
        // ACK means the GUI thread accepted the request, even if Shell still
        // has to coalesce it until attach(). A wedged event loop must not ACK.
        struct Ticket {
            Handle accepted{CreateEventW(nullptr, TRUE, FALSE, nullptr)};
            std::atomic_bool expired{false};
        };
        auto ticket = std::make_shared<Ticket>();
        if (!ticket->accepted) return "unresponsive";
        QMetaObject::invokeMethod(instance, [this, instance, automatic, ticket] {
            if (!closing && !ticket->expired) emit instance->activate(automatic);
            SetEvent(ticket->accepted.h);
        }, Qt::QueuedConnection);
        HANDLE waits[] = {ticket->accepted.h, stop.h};
        const auto result = WaitForMultipleObjects(2, waits, FALSE, 4000);
        ticket->expired = true;
        if (closing) return "shutting-down";
        return result == WAIT_OBJECT_0 ? "ACK" : "unresponsive";
    }

    void serve(DesktopInstance *instance) {
        Io io(pipe.h, stop.h);
        while (WaitForSingleObject(stop.h, 0) == WAIT_TIMEOUT) {
            if (io.run(INFINITE, [&](auto *op) { return ConnectNamedPipe(pipe.h, op); }) < 0) {
                if (GetLastError() != ERROR_NO_DATA) break;
                DisconnectNamedPipe(pipe.h);
                continue;
            }
            ULONG pid = 0;
            if (GetNamedPipeClientProcessId(pipe.h, &pid) && identity.matches(pid)) {
                const auto request = io.receive(750);
                const bool automatic = request == activateMessage(pid, true);
                if (automatic || request == activateMessage(pid, false)) {
                    if (io.send(dispatch(instance, automatic), 750))
                        io.receive(750); // wait for peer EOF, never flush indefinitely
                }
            }
            DisconnectNamedPipe(pipe.h);
        }
    }
};

DesktopInstance::Result DesktopInstance::start(const QString &domain, bool automatic)
{
    if (server || domain.isEmpty()) return Result::Failed;
    server = std::make_unique<Server>();
    auto &s = *server;
    auto &me = s.identity;
    if (!s.stop || me.sid.isEmpty() || !ProcessIdToSessionId(GetCurrentProcessId(), &me.session))
        return Result::Failed;
    const auto name = "LandRemote.Desktop.SingleInstance." +
        digest("LandRemote.Desktop.v1|" + me.sid + "|" + QString::number(me.session) + "|" + domain);
    const auto mutexName = ("Local\\" + name).toStdWString();
    const auto pipeName = ("\\\\.\\pipe\\" + name).toStdWString();
    const auto acl = ("D:P(A;;GA;;;" + me.sid + ")").toStdWString();
    PSECURITY_DESCRIPTOR sd = nullptr;
    if (!ConvertStringSecurityDescriptorToSecurityDescriptorW(acl.c_str(), SDDL_REVISION_1, &sd, nullptr))
        return Result::Failed;
    std::unique_ptr<void, decltype(&LocalFree)> security(sd, LocalFree);
    SECURITY_ATTRIBUTES sa{sizeof(sa), sd, FALSE};
    QDeadlineTimer deadline(4500);
    s.mutex.h = CreateMutexW(&sa, TRUE, mutexName.c_str());
    const auto error = GetLastError();
    if (!s.mutex) return Result::Failed;
    s.owner = error != ERROR_ALREADY_EXISTS;
    ULONG granted = 0;
    while (!s.owner && !deadline.hasExpired()) {
        {
            Handle client(CreateFileW(pipeName.c_str(), GENERIC_READ | FILE_WRITE_DATA, 0, nullptr,
                OPEN_EXISTING, FILE_FLAG_OVERLAPPED | SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION, nullptr));
            if (client) {
                ULONG pid = 0;
                if (GetNamedPipeServerProcessId(client.h, &pid) && me.matches(pid)) {
                    if (!automatic && grant && granted != pid) {
                        grant(pid);
                        granted = pid;
                    }
                    Io io(client.h);
                    if (io.send(activateMessage(GetCurrentProcessId(), automatic), deadline.remainingTime())) {
                        const auto reply = io.receive(deadline.remainingTime());
                        if (reply == "ACK") return Result::Activated;
                        if (!reply.isEmpty() && reply != "shutting-down") return Result::Failed;
                    }
                }
            }
        }
        // Contenders keep the named object alive after a crash. Elect exactly
        // one replacement by acquiring that same mutex, even on abandonment.
        const DWORD wait = WaitForSingleObject(s.mutex.h, 25);
        if (wait == WAIT_FAILED) return Result::Failed;
        s.owner = wait == WAIT_OBJECT_0 || wait == WAIT_ABANDONED;
    }
    if (!s.owner) return Result::Failed;
    // During process termination the mutex-owning thread can die before the
    // kernel has closed the old pipe. Keep exclusive ownership while it drains.
    do {
        s.pipe.h = CreateNamedPipeW(pipeName.c_str(), PIPE_ACCESS_DUPLEX | FILE_FLAG_OVERLAPPED |
            FILE_FLAG_FIRST_PIPE_INSTANCE, PIPE_TYPE_MESSAGE | PIPE_READMODE_MESSAGE | PIPE_WAIT |
            PIPE_REJECT_REMOTE_CLIENTS, 1, 128, 128, 0, &sa);
        if (s.pipe) break;
        const auto reason = GetLastError();
        if (deadline.hasExpired() || (reason != ERROR_ACCESS_DENIED && reason != ERROR_PIPE_BUSY))
            return Result::Failed;
        Sleep(20);
    } while (true);
    s.worker = std::thread(&Server::serve, &s, this);
    return Result::Primary;
}

void DesktopInstance::beginShutdown() { if (server) server->closing = true; }
#else
struct DesktopInstance::Server {};
DesktopInstance::Result DesktopInstance::start(const QString &, bool) { return Result::Primary; }
void DesktopInstance::beginShutdown() {}
#endif

DesktopInstance::DesktopInstance(GrantForeground grant) : grant(std::move(grant)) {}
DesktopInstance::~DesktopInstance() = default;
