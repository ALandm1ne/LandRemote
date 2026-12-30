#include "assist_invite.h"

#include <QtTest>

using namespace AssistInvite;

class AssistInviteTest : public QObject {
    Q_OBJECT
    const QString message = QStringLiteral(
        "【LandRemote】完整复制本消息，打开 LandRemote「远程协助」即可对我发起远程协助\n"
        "设备ID：976 035 642\n设备验证码：WUQ4HACF");

private slots:
    void formatting() {
        QCOMPARE(normalizeId(" 976 0 35 642 "), "976035642");
        QCOMPARE(formatId("976035642"), "976 035 642");
        QCOMPARE(formatId("000 123456"), "000 123 456");
        QCOMPARE(normalizeCode(" wuQ4-h aCf "), "WUQ4HACF");
        QCOMPARE(normalizeCode("aHjNpZ29"), "AHJNPZ29");
        QCOMPARE(formatInvite("976 035642", "wuq4-hacf"), message);
        for (const QString &id : QStringList{"", "12345678", "1234567890", "12345678９",
                                             "12345678a", "123-456789", "123456789\n", "123\t456789"}) {
            QVERIFY(normalizeId(id).isEmpty());
            QVERIFY(formatId(id).isEmpty());
            QVERIFY(formatInvite(id, "WUQ4HACF").isEmpty());
        }
        for (const QString &code : QStringList{"", "abcde-fg", "ABCDEFGHI", "ABCDEFG0", "ABCDEFG1",
                                               "ABCDEFGi", "ABCDEFGO", "ABCDEFG!", "ABCDEFＧH",
                                               "ABCDEFGı", "ABCD\tEFGH", "ABCDEFGH\n"}) {
            QVERIFY(normalizeCode(code).isEmpty());
            QVERIFY(formatInvite("976035642", code).isEmpty());
        }
    }

    void parse() {
        for (const QString &text : QStringList{
                 message,
                 "\r\n \t\r\n【LandRemote】\r\n设备ID: 976035642  \r\n\r\n设备验证码: wuq4-hacf \r\n",
                 "【LandRemote】邀请\r说明\r设备验证码：wuQ4 hAcF\r设备ID:976 035 642\rA\rB"}) {
            const auto parsed = parseInvite(text);
            QVERIFY(parsed.matched);
            QCOMPARE(parsed.deviceId, "976035642");
            QCOMPARE(parsed.formattedDeviceId, "976 035 642");
            QCOMPARE(parsed.code, "WUQ4HACF");
        }
    }

    void reject() {
        const QString fields = QStringLiteral("\n设备ID：976035642\n设备验证码：WUQ4HACF");
        for (const QString &text : QStringList{
                 "", " \n\r\t", fields, "【网易UU远程】" + fields, "【landremote】" + fields,
                 "转发" + message, "转发\n" + message, message + "\n" + message, message + "【LandRemote】",
                 message + "\nA\nB\nC\nD", message + "\n设备ID:123456789", message + "\n设备验证码:abcdefgh",
                 "【LandRemote】\n设备ID：976035642", "【LandRemote】\n设备验证码：WUQ4HACF",
                 "【LandRemote】\n设备ID:\n设备ID:976035642\n设备验证码:WUQ4HACF",
                 "【LandRemote】\n设备ID:12345678\n设备验证码:WUQ4HACF", message + "9",
                 message.chopped(1) + "I", message.chopped(1) + "0"}) {
            const auto parsed = parseInvite(text);
            QVERIFY2(!parsed.matched, qPrintable(text));
            QVERIFY(parsed.deviceId.isEmpty() && parsed.formattedDeviceId.isEmpty() && parsed.code.isEmpty());
        }
    }

    void invisibleCharacters() {
        for (int c : {0, 0xfeff, 0x200b, 0x200c, 0x200d, 0x200e, 0x200f, 0x202a, 0x202b, 0x202c,
                      0x202d, 0x202e, 0x2060, 0x2066, 0x2067, 0x2068, 0x2069}) {
            QVERIFY(!parseInvite(message + "\n" + QChar(c)).matched);
        }
    }

    void sizeLimits() {
        QString text = (message + "\n").leftJustified(4096, u'a');
        QVERIFY(parseInvite(text).matched);
        QVERIFY(!parseInvite(text + "a").matched);
        text = message + "\n" + QString(2600, u'界');
        text.append(QString(8192 - text.toUtf8().size(), u'a'));
        QVERIFY(text.size() < 4096);
        QCOMPARE(text.toUtf8().size(), 8192);
        QVERIFY(parseInvite(text).matched);
        QVERIFY(!parseInvite(text + "a").matched);
    }
};

QTEST_APPLESS_MAIN(AssistInviteTest)
#include "assist_invite_test.moc"
