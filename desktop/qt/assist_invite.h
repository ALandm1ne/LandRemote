#pragma once

#include <QString>

namespace AssistInvite {

struct ParsedInvite {
    bool matched = false;
    QString deviceId;
    QString formattedDeviceId;
    QString code;
};

QString normalizeId(const QString &raw);
QString formatId(const QString &raw);
QString normalizeCode(const QString &raw);
QString formatInvite(const QString &id, const QString &code);
ParsedInvite parseInvite(const QString &text);

} // namespace AssistInvite
