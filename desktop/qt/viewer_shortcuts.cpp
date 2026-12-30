#include "viewer_shortcuts.h"

namespace viewer {
namespace {
struct NamedKey { int qt; UINT vk; const char *name; };
constexpr NamedKey keys[] = {
    {Qt::Key_Home, VK_HOME, "Home"}, {Qt::Key_End, VK_END, "End"},
    {Qt::Key_Insert, VK_INSERT, "Insert"}, {Qt::Key_Delete, VK_DELETE, "Delete"},
    {Qt::Key_PageUp, VK_PRIOR, "PageUp"}, {Qt::Key_PageDown, VK_NEXT, "PageDown"},
    {Qt::Key_Left, VK_LEFT, "Left"}, {Qt::Key_Right, VK_RIGHT, "Right"},
    {Qt::Key_Up, VK_UP, "Up"}, {Qt::Key_Down, VK_DOWN, "Down"},
    {Qt::Key_Minus, VK_OEM_MINUS, "Minus"}, {Qt::Key_Equal, VK_OEM_PLUS, "Equal"},
    {Qt::Key_BracketLeft, VK_OEM_4, "BracketLeft"}, {Qt::Key_BracketRight, VK_OEM_6, "BracketRight"}
};

QString nameOf(UINT vk) {
    if ((vk >= 'A' && vk <= 'Z') || (vk >= '0' && vk <= '9')) return QString(QChar(ushort(vk)));
    if (vk >= VK_F1 && vk <= VK_F12) return QStringLiteral("F%1").arg(vk - VK_F1 + 1);
    for (const auto &k : keys) if (vk == k.vk) return QString::fromLatin1(k.name);
    return {};
}

bool parseBinding(QString value, ShortcutBinding &out) {
    out = {};
    if (value == "disabled") return true;
    auto take = [&](QLatin1StringView prefix) {
        if (!value.startsWith(prefix)) return false;
        value.remove(0, prefix.size());
        return true;
    };
    out.mods = {take(QLatin1StringView("Ctrl+")), take(QLatin1StringView("Alt+")),
                take(QLatin1StringView("Shift+")), take(QLatin1StringView("Win+"))};
    const auto m = out.mods;
    if (!(m.ctrl || m.alt || m.shift || m.win) || value.isEmpty()) return false;
    if (value.size() == 1 && nameOf(value.front().unicode()) == value) out.key = value.front().unicode();
    for (const auto &k : keys) if (value == k.name) out.key = k.vk;
    if (value.startsWith('F') && value.size() > 1) {
        const int n = value.mid(1).toInt();
        if (n >= 1 && n <= 12 && value == nameOf(VK_F1 + n - 1)) out.key = VK_F1 + n - 1;
    }
    return out.key && !(out.key == VK_DELETE && m.ctrl && m.alt) && !relativeMouseShortcut(out.key, m);
}
}

QVariantMap defaultShortcuts() {
    return {{"fullscreen","Ctrl+Alt+F"}, {"mute","Ctrl+Alt+M"}, {"sas","Ctrl+Alt+End"}};
}

bool parseShortcuts(const QVariantMap &values, ShortcutMap &out) {
    ShortcutMap map;
    if (values.size() != 3 || !parseBinding(values.value("fullscreen").toString(), map.fullscreen)
        || !parseBinding(values.value("mute").toString(), map.mute)
        || !parseBinding(values.value("sas").toString(), map.sas)
        || map.fullscreen.matches(map.mute.key, map.mute.mods)
        || map.fullscreen.matches(map.sas.key, map.sas.mods)
        || map.mute.matches(map.sas.key, map.sas.mods)) return false;
    out = map;
    return true;
}

HotkeyMods modifiers(Qt::KeyboardModifiers mods) {
    return {mods.testFlag(Qt::ControlModifier), mods.testFlag(Qt::AltModifier),
            mods.testFlag(Qt::ShiftModifier), mods.testFlag(Qt::MetaModifier)};
}

bool relativeMouseShortcut(UINT vk, HotkeyMods m) {
    return vk == 'G' && m.ctrl && m.alt && !m.shift && !m.win;
}

bool emergencyReleaseShortcut(UINT vk, HotkeyMods m) {
    return vk == VK_ESCAPE && m.ctrl && m.alt && m.shift && !m.win;
}

void GameShortcuts::rescan(UINT vk, bool down) {
    if (vk < state_.size()) state_[vk] = down ? Down : Up;
}

GameAction GameShortcuts::handle(UINT vk, bool down, DWORD flags, bool locked) {
    if (vk >= state_.size() || (flags & (LLKHF_INJECTED | LLKHF_LOWER_IL_INJECTED)))
        return GameAction::None;
    auto &state = state_[vk];
    const State prior = state;
    if (!down) state = Up;
    if (prior == Consumed) return GameAction::Consume;
    if (!down || prior == Down) return GameAction::None;
    state = Down;
    const auto m = hotkeyModsFromKeys(held(VK_LCONTROL), held(VK_RCONTROL),
                                      held(VK_LMENU), held(VK_RMENU), false,
                                      held(VK_LSHIFT) || held(VK_RSHIFT), held(VK_LWIN) || held(VK_RWIN));
    if (locked && (vk == VK_LWIN || vk == VK_RWIN || (vk == VK_TAB && m.alt)
                   || (vk == VK_DELETE && m.ctrl && m.alt))) return GameAction::System;
    if (!relativeMouseShortcut(vk, m) && !emergencyReleaseShortcut(vk, m)) return GameAction::None;
    state = Consumed;
    return vk == VK_ESCAPE ? GameAction::Release : GameAction::Toggle;
}

UINT virtualKey(int key) {
    if ((key >= 'A' && key <= 'Z') || (key >= '0' && key <= '9')) return UINT(key);
    if (key >= Qt::Key_F1 && key <= Qt::Key_F12) return VK_F1 + key - Qt::Key_F1;
    for (const auto &k : keys) if (key == k.qt) return k.vk;
    // Qt may deliver the shifted symbol instead of the underlying key.
    const auto symbols = QStringLiteral(")!@#$%^&*(");
    const auto index = symbols.indexOf(QChar(ushort(key)));
    if (key < 128 && index >= 0) return '0' + UINT(index);
    switch (key) {
    case Qt::Key_Escape: return VK_ESCAPE;
    case Qt::Key_Underscore: return VK_OEM_MINUS;
    case Qt::Key_Plus: return VK_OEM_PLUS;
    case Qt::Key_BraceLeft: return VK_OEM_4;
    case Qt::Key_BraceRight: return VK_OEM_6;
    default: return 0;
    }
}

QString recordChord(int key, Qt::KeyboardModifiers mods) {
    const auto m = modifiers(mods);
    const UINT vk = virtualKey(key);
    if (!vk || vk == VK_ESCAPE || !(m.ctrl || m.alt || m.shift || m.win) || (m.ctrl && m.alt && vk == VK_DELETE)
        || relativeMouseShortcut(vk, m)
        || mods.testFlag(Qt::KeypadModifier) || mods.testFlag(Qt::GroupSwitchModifier)) return {};
    QString text;
    if (m.ctrl) text += "Ctrl+";
    if (m.alt) text += "Alt+";
    if (m.shift) text += "Shift+";
    if (m.win) text += "Win+";
    return text + nameOf(vk);
}
}
