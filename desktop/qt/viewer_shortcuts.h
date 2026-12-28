#pragma once
#include "remote_viewer_win.h"
#include <QVariantMap>

namespace viewer {
QVariantMap defaultShortcuts();
bool parseShortcuts(const QVariantMap &values, ShortcutMap &out);
QString recordChord(int key, Qt::KeyboardModifiers mods);
UINT virtualKey(int key);
HotkeyMods modifiers(Qt::KeyboardModifiers mods);
}
