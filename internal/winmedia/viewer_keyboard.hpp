#pragma once
// Foreground viewer input routing. No HWND, OS calls, allocation, or I/O.
#include <array>
#include <windows.h>

struct HotkeyMods {
    bool ctrl, alt, shift, win;
};
inline HotkeyMods hotkeyModsFromKeys(bool lc, bool rc, bool la, bool ra, bool altCtx, bool shift, bool win) {
    return {lc || rc, (la || ra || altCtx) && !(ra && !la && !rc), shift, win};
}
enum class Shortcut { none, fullscreen, increase, decrease, automatic, sas, mute,
                      panLeft, panRight, panUp, panDown, panCenter };
inline Shortcut panShortcut(UINT vk) {
    switch (vk) {
    case VK_LEFT: return Shortcut::panLeft;
    case VK_RIGHT: return Shortcut::panRight;
    case VK_UP: return Shortcut::panUp;
    case VK_DOWN: return Shortcut::panDown;
    case VK_HOME: return Shortcut::panCenter;
    default: return Shortcut::none;
    }
}
struct ShortcutBinding {
    UINT key = 0; // zero is disabled
    HotkeyMods mods{};
    bool matches(UINT vk, HotkeyMods m) const {
        return key && key == vk && mods.ctrl == m.ctrl && mods.alt == m.alt &&
               mods.shift == m.shift && mods.win == m.win;
    }
};
struct ShortcutMap {
    ShortcutBinding fullscreen{'F', {true, true, false, false}};
    ShortcutBinding mute{'M', {true, true, false, false}};
    ShortcutBinding sas{VK_END, {true, true, false, false}};
};
inline Shortcut shortcut(UINT vk, HotkeyMods m, bool audioEnabled = false, bool bitrateHotkeys = true,
                         const ShortcutMap &bindings = {}) {
    if (!(m.ctrl || m.alt || m.shift || m.win) || (vk == VK_DELETE && m.ctrl && m.alt))
        return Shortcut::none;
    if (bindings.fullscreen.matches(vk, m)) return Shortcut::fullscreen;
    if (bindings.mute.matches(vk, m)) return audioEnabled ? Shortcut::mute : Shortcut::none;
    if (bindings.sas.matches(vk, m)) return Shortcut::sas;
    if (!m.ctrl || !m.alt || m.shift || m.win)
        return Shortcut::none;
    switch (vk) {
    case VK_OEM_PLUS:
        return bitrateHotkeys ? Shortcut::increase : Shortcut::none;
    case VK_OEM_MINUS:
        return bitrateHotkeys ? Shortcut::decrease : Shortcut::none;
    case '0':
        return bitrateHotkeys ? Shortcut::automatic : Shortcut::none;
    default:
        return Shortcut::none;
    }
}
inline bool lockKey(UINT vk) { return vk == VK_CAPITAL || vk == VK_NUMLOCK || vk == VK_SCROLL; }
struct PhysicalKey {
    UINT vk, scan;
    bool ext;
};
class KeyboardRoute {
    enum Owner { idle, local_only, sent_remote, local_hotkey };
    struct Slot {
        Owner owner;
        PhysicalKey key;
    };
    std::array<Slot, 768> slots{};
    std::array<bool, 256> local{}, held{};
    static unsigned index(PhysicalKey k) {
        return k.scan && k.scan < 256 && k.vk != VK_PAUSE && k.vk != VK_NUMLOCK ? k.scan + (k.ext ? 256 : 0)
                                                                                : 512 + (k.vk & 255);
    }
    static bool modifier(UINT vk) {
        return vk == VK_LCONTROL || vk == VK_RCONTROL || vk == VK_LMENU || vk == VK_RMENU ||
               vk == VK_LSHIFT || vk == VK_RSHIFT || vk == VK_LWIN || vk == VK_RWIN;
    }
    template <class Emit> void releaseMods(Emit emit) {
        for (auto &s : slots)
            if (s.owner == sent_remote && modifier(s.key.vk)) {
                emit(s.key, false);
                s.owner = local_hotkey;
            }
    }

  public:
    ShortcutMap bindings;
    void reset() {
        slots = {};
        held = {};
        local = {};
    }
    template <class Release> void releaseAndReset(Release release) {
        for (const auto &s : slots)
            if (s.owner == sent_remote)
                release(s.key);
        reset();
    }
    void preheld(UINT vk) {
        if (vk < 256)
            local[vk] = held[vk] = true;
    }
    // A hook refresh is not a lease boundary. Preserve ownership of keys
    // still down, release missed ups, and leave newly discovered downs local.
    template <class IsDown, class Release> void rescan(IsDown isDown, Release release) {
        for (UINT vk = 1; vk < held.size(); ++vk)
            local[vk] = held[vk] = isDown(vk);
        for (auto &s : slots) {
            if (s.owner == idle || held[s.key.vk])
                continue;
            if (s.owner == sent_remote)
                release(s.key);
            s = {};
        }
    }
    template <class Emit, class Action>
    bool route(bool active, DWORD flags, PhysicalKey k, bool down, Emit emit, Action action,
               bool supported = true, bool audioEnabled = false, bool bitrateHotkeys = true,
               bool panHotkeys = false) {
        if (!active || flags & (LLKHF_INJECTED | LLKHF_LOWER_IL_INJECTED) || k.vk >= 256)
            return false;
        auto &s = slots[index(k)];
        // SAS always wins, even if Delete was already down when Ctrl+Alt arrived.
        if (k.vk == VK_DELETE && (held[VK_LCONTROL] || held[VK_RCONTROL]) &&
            (held[VK_LMENU] || held[VK_RMENU])) {
            if (s.owner == sent_remote)
                emit(s.key, false);
            releaseMods(emit);
            s = {down ? local_only : idle, k};
            held[k.vk] = down;
            local[k.vk] = down;
            return false;
        }
        if (!down) {
            held[k.vk] = false;
            local[k.vk] = false;
            auto prior = s;
            s = {};
            if (prior.owner == sent_remote)
                emit(prior.key, false);
            return prior.owner == sent_remote || prior.owner == local_hotkey;
        }
        if (s.owner != idle)
            return s.owner != local_only;
        held[k.vk] = true;
        s = {local_only, k};
        if (local[k.vk] || lockKey(k.vk))
            return false; // let USER update toggle bits, never inject raw lock edges
        auto m =
            hotkeyModsFromKeys(held[VK_LCONTROL], held[VK_RCONTROL], held[VK_LMENU], held[VK_RMENU], false,
                               held[VK_LSHIFT] || held[VK_RSHIFT], held[VK_LWIN] || held[VK_RWIN]);
        // AltGr synthesizes left Ctrl. Never mistake that for a Ctrl-only binding.
        const bool altGr = held[VK_RMENU] && !held[VK_LMENU] && !held[VK_RCONTROL];
        auto cmd = altGr ? Shortcut::none : shortcut(k.vk, m, audioEnabled, bitrateHotkeys, bindings);
        if (panHotkeys && m.ctrl && m.alt && !m.shift && !m.win && cmd == Shortcut::none &&
            !bindings.mute.matches(k.vk, m))
            cmd = panShortcut(k.vk);
        if (cmd != Shortcut::none) {
            releaseMods(emit);
            s.owner = local_hotkey;
            action(cmd);
            return true;
        }
        if (!supported)
            return false; // no remote representation: keep both edges local
        s.owner = sent_remote;
        emit(k, true);
        return true;
    }
};
