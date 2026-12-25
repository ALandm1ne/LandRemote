#pragma once
#include <QObject>
#include <functional>
#include <memory>

class DesktopInstance final : public QObject {
    Q_OBJECT
public:
    enum class Result { Primary, Activated, Failed };
    using GrantForeground = std::function<void(quint32)>;
    explicit DesktopInstance(GrantForeground grant);
    ~DesktopInstance() override;
    static QString domain(const QString &stateDir, const QString &instanceKey);
    Result start(const QString &domain, bool automatic);
    void beginShutdown();
signals:
    void activate(bool automatic);
private:
    struct Server;
    std::unique_ptr<Server> server;
    GrantForeground grant;
};
