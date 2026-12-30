#include "assist_invite.h"

#include <QStringTokenizer>

namespace AssistInvite {
namespace {
constexpr QStringView prefix = u"【LandRemote】";
constexpr QStringView idLabel = u"设备ID";
constexpr QStringView codeLabel = u"设备验证码";

bool forbidden(QChar ch) {
    const auto c = ch.unicode();
    return c == 0 || c == 0xfeff || (c >= 0x200b && c <= 0x200f)
        || (c >= 0x202a && c <= 0x202e) || c == 0x2060 || (c >= 0x2066 && c <= 0x2069);
}
} // namespace

QString normalizeId(const QString &raw) {
    QString id;
    for (QChar c : raw) {
        if (c == u' ') continue;
        if (c < u'0' || c > u'9' || id.size() == 9) return {};
        id.append(c);
    }
    return id.size() == 9 ? id : QString{};
}

QString formatId(const QString &raw) {
    QString id = normalizeId(raw);
    if (!id.isEmpty()) id.insert(6, u' ').insert(3, u' ');
    return id;
}

QString normalizeCode(const QString &raw) {
    constexpr QStringView alphabet = u"ABCDEFGHJKLMNPQRSTUVWXYZ23456789";
    QString code;
    for (QChar c : raw) {
        if (c == u' ' || c == u'-') continue;
        if (c >= u'a' && c <= u'z') c = c.toUpper();
        if (!alphabet.contains(c) || code.size() == 8) return {};
        code.append(c);
    }
    return code.size() == 8 ? code : QString{};
}

QString formatInvite(const QString &id, const QString &code) {
    const QString formatted = formatId(id);
    const QString normalized = normalizeCode(code);
    if (formatted.isEmpty() || normalized.isEmpty()) return {};
    return QStringLiteral("【LandRemote】完整复制本消息，打开 LandRemote「远程协助」即可对我发起远程协助\n"
                          "设备ID：%1\n设备验证码：%2").arg(formatted, normalized);
}

ParsedInvite parseInvite(const QString &text) {
    if (text.isEmpty() || text.size() > 4096 || text.toUtf8().size() > 8192) return {};
    for (QChar c : text) {
        if (forbidden(c)) return {};
    }
    if (text.count(prefix) != 1) return {};

    QString lines = text;
    lines.replace(QStringLiteral("\r\n"), QStringLiteral("\n")).replace(u'\r', u'\n');
    ParsedInvite invite;
    int count = 0;
    for (QStringView line : QStringView(lines).tokenize(u'\n')) {
        if (line.trimmed().isEmpty()) continue;
        if (++count > 6 || (count == 1 && !line.startsWith(prefix))) return {};

        auto field = [line](QStringView label) {
            return line.size() > label.size() && line.startsWith(label)
                && (line[label.size()] == u'：' || line[label.size()] == u':');
        };
        if (field(idLabel)) {
            if (!invite.deviceId.isEmpty()) return {};
            invite.deviceId = normalizeId(line.sliced(idLabel.size() + 1).toString());
            if (invite.deviceId.isEmpty()) return {};
        } else if (field(codeLabel)) {
            if (!invite.code.isEmpty()) return {};
            invite.code = normalizeCode(line.sliced(codeLabel.size() + 1).toString());
            if (invite.code.isEmpty()) return {};
        }
    }
    if (invite.deviceId.isEmpty() || invite.code.isEmpty()) return {};
    invite.formattedDeviceId = formatId(invite.deviceId);
    invite.matched = true;
    return invite;
}

} // namespace AssistInvite
