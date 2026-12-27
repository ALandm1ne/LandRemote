//go:build windows && cgo && landremote_mediatest

#ifdef LANDREMOTE_OWN_WINDOW_TEST
#include "viewer_keyboard.hpp"
// Exercise the production router with synthetic data only (no HWND or hook).
extern "C" int lr_test_keyboard_route() {
    KeyboardRoute r;
    PhysicalKey ctrl{VK_LCONTROL, 0x1d, false}, alt{VK_LMENU, 0x38, false}, ralt{VK_RMENU, 0x38, true},
        f{'F', 0x21, false}, a{'A', 0x1e, false}, del{VK_DELETE, 0x53, true};
    int downs = 0, ups = 0, commands = 0;
    Shortcut last = Shortcut::none;
    PhysicalKey lastDown{}, lastUp{};
    bool bitrateHotkeys = true, audioEnabled = false;
    auto edge = [&](PhysicalKey k, bool d, DWORD flags = 0, bool active = true) {
        return r.route(
            active, flags, k, d,
            [&](PhysicalKey x, bool down) {
                if (down) {
                    ++downs;
                    lastDown = x;
                } else {
                    ++ups;
                    lastUp = x;
                }
            },
            [&](Shortcut s) {
                last = s;
                ++commands;
            }, true, audioEnabled, bitrateHotkeys);
    };
    if (edge(a, true, LLKHF_INJECTED) || edge(a, true, LLKHF_LOWER_IL_INJECTED) || edge(a, true, 0, false) ||
        downs)
        return 1;
    r.preheld(a.vk);
    if (edge(a, true) || edge(a, false) || downs || ups)
        return 2;
    if (!edge(a, true) || !edge(a, true) || downs != 1 || !edge(a, false) || ups != 1 ||
        lastUp.scan != a.scan || edge(a, false))
        return 3;
    if (!edge(ctrl, true) || !edge(alt, true) || !edge(f, true) || !edge(f, true) || commands != 1 ||
        last != Shortcut::fullscreen || downs != 3 || ups != 3)
        return 4;
    if (!edge(alt, false) || !edge(ctrl, false) || !edge(f, false) || ups != 3)
        return 5;
    if (!edge(ctrl, true) || !edge(ralt, true) || !edge(f, true) || commands != 1 || downs != 6)
        return 6;
    r.reset(); // focus-loss barrier releases all on host; unmatched local ups
               // stay local
    if (edge(ctrl, false) || edge(ralt, false) || edge(f, false) || ups != 3)
        return 7;
    if (!edge(ctrl, true) || !edge(alt, true) || edge(del, true) || edge(del, false) || ups != 5 ||
        !edge(ctrl, false) || !edge(alt, false))
        return 8;
    const PhysicalKey plus{VK_OEM_PLUS, 0x0d, false}, minus{VK_OEM_MINUS, 0x0c, false},
        zero{'0', 0x0b, false}, mute{'M', 0x32, false}, end{VK_END, 0x4f, true};
    const PhysicalKey win{VK_RWIN, 0x5c, true}, shift{VK_LSHIFT, 0x2a, false};
    auto chord = [&](PhysicalKey key, Shortcut expected) {
        const int d = downs, u = ups, c = commands;
        if (!edge(ctrl, true) || !edge(alt, true) || !edge(key, true) || !edge(key, true))
            return false;
        if (expected != Shortcut::none)
            return commands == c + 1 && last == expected && downs == d + 2 && ups == u + 2 &&
                   edge(key, false) && edge(alt, false) && edge(ctrl, false) && ups == u + 2 &&
                   commands == c + 1;
        // Forward the trigger once and keep both modifiers held until their own physical ups.
        return downs == d + 3 && lastDown.vk == key.vk && ups == u &&
               edge(key, false) && ups == u + 1 && lastUp.vk == key.vk &&
               edge(alt, false) && ups == u + 2 && lastUp.vk == alt.vk &&
               edge(ctrl, false) && ups == u + 3 && lastUp.vk == ctrl.vk && commands == c;
    };
    for (bool enabled : {true, false}) {
        bitrateHotkeys = enabled;
        if (!chord(plus, enabled ? Shortcut::increase : Shortcut::none) ||
            !chord(minus, enabled ? Shortcut::decrease : Shortcut::none) ||
            !chord(zero, enabled ? Shortcut::automatic : Shortcut::none))
            return 9;
        audioEnabled = false;
        if (!chord(mute, Shortcut::none))
            return 22;
        audioEnabled = true;
        if (!chord(f, Shortcut::fullscreen) || !chord(mute, Shortcut::mute) || !chord(end, Shortcut::sas))
            return 23;
        // AltGr, Shift or Win suppress shortcuts. Blur releases every forwarded key exactly once.
        for (PhysicalKey mod : {ralt, shift, win}) {
            const int d = downs, u = ups, c = commands;
            const bool altGr = mod.vk == ralt.vk;
            if (!edge(ctrl, true) || (!altGr && !edge(alt, true)) || !edge(mod, true) ||
                !edge(f, true) || commands != c || downs != d + (altGr ? 3 : 4) || ups != u)
                return 24;
            r.releaseAndReset([&](PhysicalKey) { ++ups; });
            if (ups != u + (altGr ? 3 : 4) || edge(f, false) || edge(mod, false) ||
                edge(alt, false) || edge(ctrl, false))
                return 25;
        }
    }
    bitrateHotkeys = true;
    audioEnabled = false;
    // Even with supported=true, both lock edges and auto-repeat must reach USER;
    // only the later dequeued WM_KEYDOWN publishes a lock-state snapshot.
    const auto oldDowns = downs, oldUps = ups, oldCommands = commands;
    for (PhysicalKey k : {PhysicalKey{VK_CAPITAL, 0x3a, false}, PhysicalKey{VK_NUMLOCK, 0x45, true},
                          PhysicalKey{VK_NUMLOCK, 0x45, false}, PhysicalKey{VK_SCROLL, 0x46, false}}) {
        if (edge(k, true) || edge(k, true) || edge(k, false) || downs != oldDowns || ups != oldUps ||
            commands != oldCommands)
            return 10;
    }
    PhysicalKey left{VK_CONTROL, 0x1d, false}, right{VK_RCONTROL, 0x1d, true};
    if (!edge(left, true) || !edge(right, true) || !edge(left, false) || lastUp.ext || !edge(right, false) ||
        !lastUp.ext)
        return 11;
    r.reset();
    if (!edge(del, true) || !edge(ctrl, true) || !edge(alt, true))
        return 12;
    int before = ups;
    if (edge(del, true) || ups != before + 3 || edge(del, false) || !edge(ctrl, false) || !edge(alt, false))
        return 13;
    if (!edge(a, true) || edge(a, false, LLKHF_INJECTED) || !edge(a, false) || ups != before + 4)
        return 14;
    // Fullscreen changes picture geometry, not ownership of later bare keys.
    edge(ctrl, true); edge(alt, true); edge(f, true); edge(f, false);
    edge(ctrl, false); edge(alt, false);
    for (PhysicalKey k : {PhysicalKey{VK_LWIN, 0x5b, true}, PhysicalKey{VK_RWIN, 0x5c, true},
                          alt, ralt, PhysicalKey{VK_LSHIFT, 0x2a, false}}) {
        const int priorDowns = downs, priorUps = ups;
        if (last != Shortcut::fullscreen || !edge(k, true) || !edge(k, true) || !edge(k, false) ||
            downs != priorDowns + 1 || ups != priorUps + 1 || lastUp.vk != k.vk)
            return 15;
    }
    r.reset();
    const auto beforeSAS = commands, beforeSASDowns = downs, beforeSASUps = ups;
    if (!edge(ctrl, true) || !edge(alt, true) || !edge(end, true) || !edge(end, true) ||
        commands != beforeSAS + 1 || last != Shortcut::sas || downs != beforeSASDowns + 2 ||
        ups != beforeSASUps + 2 || lastUp.vk != alt.vk)
        return 16;
    // Local Delete still passes through while the SAS modifiers remain physically held.
    if (edge(del, true) || edge(del, false) || !edge(end, false) || !edge(ctrl, false) || !edge(alt, false) ||
        ups != beforeSASUps + 2 || commands != beforeSAS + 1)
        return 17;
    if (shortcut(VK_END, {true, true, true, false}) != Shortcut::none ||
        shortcut(VK_END, {true, true, false, true}) != Shortcut::none)
        return 18;
    before = ups;
    if (!edge(ctrl, true) || !edge(alt, true) || !edge(win, true) || !edge(shift, true) ||
        edge(del, true) || edge(del, false) || ups != before + 4 ||
        !edge(ctrl, false) || !edge(alt, false) || !edge(win, false) || !edge(shift, false) || ups != before + 4)
        return 19;
    // Refresh sees Win still held, a missed Alt-up, and a new local A-down.
    edge(win, true);
    edge(alt, true);
    before = ups;
    r.rescan([&](UINT vk) { return vk == win.vk || vk == a.vk; },
             [&](PhysicalKey k) { ++ups; lastUp = k; });
    if (ups != before + 1 || lastUp.vk != alt.vk || edge(alt, false) || edge(a, true) || edge(a, false) ||
        !edge(win, true) || !edge(win, false) || ups != before + 2 || lastUp.vk != win.vk)
        return 20;
    for (PhysicalKey trigger : {f, mute, plus, minus, zero, end}) {
        edge(ctrl, true);
        edge(alt, true);
        int released = 0;
        bool firedAfterRelease = false;
        if (!r.route(true,0,trigger,true,
                     [&](PhysicalKey k, bool down) {
                         if (!down && k.vk == ctrl.vk) released |= 1;
                         if (!down && k.vk == alt.vk) released |= 2;
                     },
                     [&](Shortcut) { firedAfterRelease = released == 3; },true,true) ||
            !firedAfterRelease || !edge(trigger,false) || !edge(ctrl,false) || !edge(alt,false))
            return 21;
    }
    return 0;
}
#endif
