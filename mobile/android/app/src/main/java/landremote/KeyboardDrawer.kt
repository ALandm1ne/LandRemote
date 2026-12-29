package landremote

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Checkbox
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.selected
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.viewinterop.AndroidView

private enum class KeyboardTab(val title: String) {
    IME("输入法"), SHORTCUTS("快捷键"), PC("电脑键盘")
}

/** Only mounted for an explicitly authorized desktop session. No saveable draft or modifiers. */
@Composable
internal fun KeyboardDrawer(
    state: ControlUi,
    owner: ControlCoordinator,
    onClose: () -> Unit,
    modifier: Modifier,
    shortcuts: ShortcutEditorState,
) {
    var tab by remember(owner) { mutableStateOf(KeyboardTab.IME) }
    val enabled = state.inputReady && !state.textBusy
    val colors = MaterialTheme.colorScheme
    Column(modifier.fillMaxWidth().background(colors.surface.copy(alpha = 0.97f)).padding(horizontal = 6.dp)) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            for (choice in KeyboardTab.entries) {
                KeyCap(choice.title, Modifier.weight(1f), enabled = !shortcuts.editing, active = tab == choice) {
                    if (tab != choice) {
                        owner.closeEditor()
                        owner.clearModifiers()
                        tab = choice
                    }
                }
            }
            KeyCap("×", Modifier.width(48.dp).semantics { contentDescription = "关闭键盘" }) {
                owner.closeEditor()
                owner.clearModifiers()
                onClose()
            }
        }
        if (tab == KeyboardTab.IME) {
            ImePanel(state, owner)
        } else {
            // Keep both key layouts at the same height to avoid a video resize on every tab switch.
            BoxWithConstraints(Modifier.fillMaxWidth().height(278.dp)) {
                val wide = maxWidth >= 560.dp
                val caps = ShortcutBar.CAPS in state.armedKeys
                val keyHeight = ((maxHeight - if (wide) 40.dp else 76.dp) / 5).coerceIn(28.dp, 44.dp)
                key(tab) {
                    Column(Modifier.fillMaxWidth().verticalScroll(rememberScrollState())) {
                        if (tab == KeyboardTab.SHORTCUTS) {
                            ShortcutGrid(enabled, caps, wide, shortcuts, owner::shortcut)
                        } else {
                            PcPanel(state.armedKeys, enabled, wide, keyHeight, owner)
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun ImePanel(state: ControlUi, owner: ControlCoordinator) {
    // Wait for the post-layout presentation. After a denial, send or focus change,
    // only a new explicit tap can request another target.
    var requested by remember(owner) { mutableStateOf(false) }
    LaunchedEffect(owner, state.textEnabled) {
        if (!requested && state.textEnabled) {
            requested = true
            owner.openEditor()
        }
    }
    val editor = state.editor
    Column(Modifier.fillMaxWidth().verticalScroll(rememberScrollState())) {
        if (editor != null) {
            key(editor) {
                AndroidView(
                    factory = { EditorBar(it, editor, owner::closeEditor, owner::send) },
                    modifier = Modifier.fillMaxWidth(),
                    update = { it.allowSend(state.inputReady) },
                )
            }
        } else {
            Row(Modifier.fillMaxWidth().padding(6.dp), verticalAlignment = Alignment.CenterVertically) {
                val status = if (state.inputReady && !state.textEnabled && !state.textBusy) {
                    "远端未开放文字输入"
                } else state.status
                Text(status, Modifier.weight(1f), color = MaterialTheme.colorScheme.secondary,
                    style = MaterialTheme.typography.bodySmall)
                KeyCap("确认输入位置", Modifier.width(120.dp), enabled = state.textEnabled) {
                    requested = true
                    owner.openEditor()
                }
            }
        }
    }
}

@Composable
private fun ShortcutGrid(
    enabled: Boolean, caps: Boolean, wide: Boolean, state: ShortcutEditorState, send: (String) -> Unit,
) {
    val cards = state.catalog?.cards ?: return
    val editing = state.editing
    Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
        Text(if (editing) "点按卡片修改" else "常用组合键", Modifier.weight(1f).padding(start = 6.dp),
            color = palette.onSurfaceVariant, fontSize = 13.sp)
        if (editing) {
            KeyCap("还原", Modifier.width(62.dp)) { state.modal = ShortcutModal.Restore }
        }
        KeyCap(if (editing) "完成" else "编辑", Modifier.width(62.dp), active = editing) {
            state.edit(!editing)
        }
    }
    if (state.error.isNotEmpty() && state.modal == null) Text(state.error, color = palette.error)
    val columns = if (wide && !editing) 6 else if (wide) 4 else 2
    val first = if (editing) -1 else 0
    val height = if (wide) 72.dp else 50.dp
    for (row in (first until cards.size).chunked(columns)) {
        Row(Modifier.fillMaxWidth()) {
            for (index in row) {
                if (index == -1) {
                    KeyCap("+ 添加", Modifier.weight(1f).height(height), active = true) {
                        state.modal = ShortcutModal.Edit(null)
                    }
                    continue
                }
                val item = cards[index]
                val lock = item.command == ShortcutBar.CAPS
                Box(Modifier.weight(1f)) {
                    KeyCap(
                        item.combo, Modifier.fillMaxWidth().height(height).padding(end = if (editing) 18.dp else 0.dp),
                        enabled = if (editing) !lock else enabled, active = lock && caps,
                        subtitle = if (lock) item.label + " · 本地" else item.label,
                    ) {
                        if (editing) state.modal = ShortcutModal.Edit(index) else send(item.command)
                    }
                    if (editing) {
                        Box(Modifier.align(Alignment.TopEnd).size(30.dp).padding(3.dp)
                            .clip(CircleShape).background(Color(0xFFC72D43))
                            .semantics { contentDescription = "删除${item.label}" }
                            .clickable(role = Role.Button) { state.modal = ShortcutModal.Delete(index) },
                            contentAlignment = Alignment.Center) {
                            Text("−", color = Color.White, fontWeight = FontWeight.Bold)
                        }
                    }
                }
            }
            repeat(columns - row.size) { Spacer(Modifier.weight(1f)) }
        }
    }
}

@Composable
private fun PcPanel(
    armed: Set<String>,
    enabled: Boolean,
    wide: Boolean,
    keyHeight: Dp,
    owner: ControlCoordinator,
) {
    var combo by remember(owner) { mutableStateOf(true) }
    var page by remember(owner) { mutableIntStateOf(0) }
    val pageSelector: @Composable (Modifier) -> Unit = { modifier ->
        Row(modifier) {
            for ((index, title) in listOf("字母与数字", "符号与功能键").withIndex()) {
                val active = page == index
                val label = if (wide && index == 0) "字母" else if (wide) "符号" else title
                KeyCap((if (active) "● " else "○ ") + label, Modifier.weight(1f).height(32.dp),
                    active = active) { page = index }
            }
        }
    }
    Row(Modifier.fillMaxWidth().height(if (wide) 40.dp else 44.dp).horizontalScroll(rememberScrollState()),
        verticalAlignment = Alignment.CenterVertically) {
        Row(Modifier.toggleable(combo, role = Role.Checkbox) {
            owner.clearModifiers()
            combo = it
        }.padding(horizontal = 4.dp), verticalAlignment = Alignment.CenterVertically) {
            Checkbox(checked = combo, onCheckedChange = null)
            Text("组合键模式", fontSize = 12.sp)
        }
        for (name in ShortcutBar.modifierNames) {
            KeyCap(name, Modifier.width(48.dp), enabled && combo, name in armed) { owner.shortcut(name) }
        }
        if (ShortcutBar.CAPS in armed) {
            KeyCap("本地大写", Modifier.width(76.dp), enabled, active = true) { owner.shortcut(ShortcutBar.CAPS) }
        }
        if (wide) pageSelector(Modifier.width(150.dp))
    }
    if (!wide) pageSelector(Modifier.fillMaxWidth())
    for (row in ShortcutBar.pages[page]) {
        Row(Modifier.fillMaxWidth()) {
            for (name in row) {
                val weight = if (name == "Space") 2f else 1f
                KeyCap(name, Modifier.weight(weight).height(keyHeight), enabled) {
                    owner.shortcut(name)
                }
            }
        }
    }
}

@Composable
internal fun KeyCap(
    title: String,
    modifier: Modifier,
    enabled: Boolean = true,
    active: Boolean = false,
    subtitle: String? = null,
    onTap: () -> Unit,
) {
    val colors = MaterialTheme.colorScheme
    val fill = if (active) colors.secondary else Color(0xFF233455)
    val ink = if (active) colors.surface else colors.onSurface
    Column(
        modifier.heightIn(min = 44.dp).padding(2.dp).clip(RoundedCornerShape(8.dp))
            .background(fill).semantics { selected = active }.clickable(enabled, role = Role.Button, onClick = onTap),
        verticalArrangement = Arrangement.Center,
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        Text(title, color = if (enabled) ink else colors.onSurfaceVariant.copy(alpha = 0.6f),
            fontWeight = FontWeight.Medium, fontSize = 13.sp, lineHeight = 17.sp, maxLines = 1,
            overflow = TextOverflow.Ellipsis)
        if (subtitle != null) {
            Text(subtitle, fontSize = 11.sp, lineHeight = 15.sp, maxLines = 1,
                color = if (active) ink else colors.onSurfaceVariant)
        }
    }
}
