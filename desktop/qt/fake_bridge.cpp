#include <QDir>
#include <QFile>
#include <QJsonArray>
#include <QJsonDocument>
#include <QJsonObject>
#include <iostream>

// Test-only entry point. Never log request bodies (the token is write-only).
int main(int argc, char **argv)
{
    if (argc != 4) return 2;
    QDir dir(QString::fromLocal8Bit(argv[3]));
    QFile fixture(dir.filePath("synthetic.fixture"));
    const auto scenario = fixture.open(QIODevice::ReadOnly) ? fixture.readAll() : QByteArray{};
    fixture.close();
    if (!scenario.startsWith("diag-")) return 3;
    QFile trace(dir.filePath("synthetic.trace"));
    if (!trace.open(QIODevice::WriteOnly)) return 4;
    const QString path = "C:/Downloads/landremote-diag-20261223-123456.zip";
    QString url;
    bool hasToken = false, exported = false, uploading = false;
    std::string line;
    while (std::getline(std::cin, line)) {
        const auto req = QJsonDocument::fromJson(QByteArray::fromStdString(line)).object();
        const auto op = req["op"].toString();
        if (req["v"] != 1) return 5;
        trace.write(QJsonDocument(QJsonObject{{"op", op}}).toJson(QJsonDocument::Compact) + '\n');
        trace.flush();
        if (op == "quit") break;
        QJsonObject reply{{"v", 1}, {"ok", true}, {"code", "ok"}, {"message", ""}};
        if (op == "snapshot" || op == "list-audio-outputs" || op == "get-cache-info" || op == "get-firewall-status") {
            reply["closeMode"] = "exit";
            reply["themeMode"] = scenario == "diag-dark" ? "dark" : "light";
            reply["devices"] = QJsonArray{};
            reply["host"] = "在线";
            reply["canDisconnect"] = false;
            if (op == "snapshot" && uploading) {
                uploading = false;
                if (hasToken)
                    reply["diagUpload"] = QJsonObject{{"reference", "LR-3018"}, {"sizeBytes", 1552}, {"statusCode", 201}};
                else
                    reply["diagUploadError"] = "上传失败（HTTP 401），请检查访问令牌。";
            }
        } else if (op == "get-diag-config" || op == "set-diag-config") {
            if (op == "set-diag-config") {
                const auto next = req["uploadUrl"].toString();
                if (next != url || req["clearToken"].toBool()) hasToken = false;
                if (!req["token"].toString().isEmpty()) hasToken = true;
                url = next;
            }
            reply["diagConfig"] = QJsonObject{{"uploadUrl", url}, {"hasToken", hasToken},
                                               {"defaultExportDir", "C:/Downloads"}, {"token", "unexpected-secret"}};
        } else if (op == "export-diag") {
            exported = true;
            reply["diagExport"] = QJsonObject{{"path", path}, {"sizeBytes", 1536}};
        } else if (op == "reveal-path") {
            if (!exported || req["path"] != path) return 6;
        } else if (op == "upload-diag") {
            if (url.isEmpty() || req["uploadUrl"] != url || !req["background"].toBool() || req.size() != 4) return 7;
            uploading = true;
            reply["diagPending"] = true;
        } else return 8;
        std::cout << QJsonDocument(reply).toJson(QJsonDocument::Compact).constData() << std::endl;
    }
    return 0;
}
