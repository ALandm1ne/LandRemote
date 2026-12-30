#pragma once
#pragma push_macro("emit")
#pragma push_macro("slots")
#undef emit
#undef slots
#include "viewer_keyboard.hpp"
#pragma pop_macro("slots")
#pragma pop_macro("emit")
#include <QVariantMap>

namespace viewer {
QVariantMap defaultShortcuts();
bool parseShortcuts(const QVariantMap &values, ShortcutMap &out);
QString recordChord(int key, Qt::KeyboardModifiers mods);
UINT virtualKey(int key);
HotkeyMods modifiers(Qt::KeyboardModifiers mods);
bool relativeMouseShortcut(UINT vk, HotkeyMods mods);
bool emergencyReleaseShortcut(UINT vk, HotkeyMods mods);

enum class GameAction { None, Toggle, Release, System, Consume };
class GameShortcuts {
public:
    GameAction handle(UINT vk, bool down, DWORD flags, bool locked);
    void rescan(UINT vk, bool down);
    bool held(UINT vk) const { return vk < state_.size() && state_[vk] == Down; }
private:
    // The low-level hook can consume modifier downs before USER updates
    // GetAsyncKeyState. Keep physical state across game mode transitions.
    enum State : unsigned char { Up, Down, Consumed };
    std::array<State, 256> state_{};
};
}
