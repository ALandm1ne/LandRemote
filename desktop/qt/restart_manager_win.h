#pragma once
#include "shell.h"
#include <QAbstractNativeEventFilter>
#include <windows.h>

class RestartManagerFilter final : public QAbstractNativeEventFilter {
public:
    explicit RestartManagerFilter(Shell &shell) : shell(shell) {}

    bool nativeEventFilter(const QByteArray &type, void *message, qintptr *result) override
    {
        if (type != "windows_generic_MSG" && type != "windows_dispatcher_MSG") return false;
        const auto *msg = static_cast<const MSG *>(message);
        if (msg->message == WM_POWERBROADCAST && msg->wParam == PBT_APMRESUMEAUTOMATIC) {
            shell.notifySystemResume();
            return false;
        }
        if (!(msg->lParam & ENDSESSION_CLOSEAPP)) return false;
        switch (msg->message) {
        case WM_QUERYENDSESSION:
            if (result) *result = shell.hasActiveSession() ? FALSE : TRUE;
            return true;
        case WM_ENDSESSION:
            // A session can start after the query and before shutdown is confirmed.
            if (msg->wParam && (!shell.hasActiveSession() || (msg->lParam & ENDSESSION_CRITICAL)))
                shell.exitForSystemShutdown();
            if (result) *result = 0;
            return true;
        default:
            return false;
        }
    }

private:
    Shell &shell;
};
