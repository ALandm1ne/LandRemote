package landremote

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.TextRange
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.TextFieldValue
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import java.io.File
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

internal sealed interface ShortcutModal {
    data class Edit(val index: Int?) : ShortcutModal
    data class Delete(val index: Int) : ShortcutModal
    object Restore : ShortcutModal
}

internal class ShortcutEditorState(private val fence: () -> Unit) {
    var catalog by mutableStateOf<ShortcutCatalog?>(null)
    var editing by mutableStateOf(false)
        private set
    var modal by mutableStateOf<ShortcutModal?>(null)
    var error by mutableStateOf("")

    fun reset() {
        editing = false
        modal = null
        error = ""
    }

    fun edit(enabled: Boolean) {
        reset()
        editing = enabled
        // Fence hardware keys and held edges too. Name input belongs to this device.
        fence()
    }
}

/** Stay inside the secure activity window. A separate dialog would revoke foreground ownership. */
@Composable
internal fun ShortcutOverlay(state: ShortcutEditorState) {
    val file = File(LocalContext.current.filesDir, "shortcuts.json")
    LaunchedEffect(state, file) {
        if (state.catalog != null) return@LaunchedEffect
        state.catalog = withContext(Dispatchers.IO) { runCatching { ShortcutCatalog.load(file) } }
            .getOrElse {
                state.error = "无法读取快捷键，已载入默认设置"
                ShortcutCatalog.defaults()
            }
    }
    val scope = rememberCoroutineScope()
    var saving by remember(state) { mutableStateOf(false) }
    val dismiss = {
        state.modal = null
        state.error = ""
    }
    BackHandler(enabled = state.editing) {
        if (!saving) {
            if (state.modal == null) state.edit(false) else dismiss()
        }
    }
    val modal = state.modal ?: return
    val catalog = state.catalog ?: return
    fun save(next: ShortcutCatalog) {
        if (saving) return
        saving = true
        scope.launch {
            val result = withContext(Dispatchers.IO) { runCatching { next.save(file) } }
            saving = false
            if (result.isSuccess) {
                state.catalog = next
                dismiss()
            } else state.error = "保存失败，请检查设备存储空间"
        }
    }

    if (modal is ShortcutModal.Edit) {
        ShortcutEditor(modal.index?.let { catalog.cards[it] }, state.error, saving, dismiss) { keys, label ->
            save(catalog.put(modal.index, keys, label))
        }
        return
    }
    val remove = (modal as? ShortcutModal.Delete)?.index
    Surface(Modifier.fillMaxSize(), color = Color.Black.copy(alpha = 0.55f)) {
        Box(Modifier.padding(16.dp), contentAlignment = Alignment.Center) {
            Surface(Modifier.widthIn(max = 360.dp), shape = RoundedCornerShape(20.dp)) {
                Column(Modifier.verticalScroll(rememberScrollState()).padding(20.dp),
                    verticalArrangement = Arrangement.spacedBy(14.dp)) {
                    Text(if (remove == null) "还原快捷键？" else "删除快捷键？",
                        style = MaterialTheme.typography.titleLarge)
                    val message = if (remove == null) "将移除自定义快捷键，并恢复默认的 12 个快捷键。"
                    else "确认移除「" + catalog.cards[remove].label + "」" + catalog.cards[remove].combo + "？"
                    Text(message, color = palette.onSurfaceVariant)
                    if (state.error.isNotEmpty()) Text(state.error, color = palette.error)
                    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.End) {
                        TextButton(onClick = dismiss, enabled = !saving) { Text("取消", color = palette.secondary) }
                        TextButton(onClick = {
                            save(if (remove == null) ShortcutCatalog.defaults() else catalog.remove(remove))
                        }, enabled = !saving) {
                            Text(if (remove == null) "还原" else "删除", color = palette.error)
                        }
                    }
                }
            }
        }
    }
}

private val compactRows = listOf(ShortcutBar.modifierNames.toList() + ShortcutBar.CAPS) + ShortcutBar.pages.flatten()
private val pcRows = listOf(
    listOf("Esc") + (1..12).map { "F$it" } + listOf("PrtScr", "Del"),
    "`1234567890-=".map(Char::toString) + "Backspace",
    listOf("Tab") + "QWERTYUIOP[]\\".map(Char::toString),
    listOf(ShortcutBar.CAPS) + "ASDFGHJKL;'".map(Char::toString) + "Enter",
    listOf("Shift") + "ZXCVBNM,./".map(Char::toString) + listOf("▲", "Home", "PgUp"),
    listOf("Ctrl", "Win", "Alt", "Space", "Ins", "◀", "▼", "▶", "End", "PgDn"),
)

@Composable
private fun ShortcutEditor(
    item: ShortcutItem?, error: String, saving: Boolean, cancel: () -> Unit, save: (List<String>, String) -> Unit,
) {
    var keys by remember(item) { mutableStateOf(item?.combo?.split('+').orEmpty()) }
    var name by remember(item) { mutableStateOf(TextFieldValue(item?.label.orEmpty())) }
    var warning by remember { mutableStateOf("") }
    val focus = LocalFocusManager.current
    val invalid = ShortcutBar.chordError(keys)
    val ready = !saving && invalid == null && ShortcutCatalog.validName(name.text)
    val combo: @Composable (Modifier) -> Unit = { modifier ->
        Row(modifier, verticalAlignment = Alignment.CenterVertically) {
            Text(keys.joinToString("+").ifEmpty { "点按下方按键" }, Modifier.weight(1f),
                style = MaterialTheme.typography.titleMedium, color = palette.secondary)
            KeyCap("×", Modifier.width(44.dp).semantics { contentDescription = "清空组合键" }) {
                keys = emptyList()
                warning = ""
            }
        }
    }
    val label: @Composable (Modifier) -> Unit = { modifier ->
        OutlinedTextField(
            value = name, onValueChange = { value ->
                // Permit a longer uncommitted pinyin composition. Truncate only committed text.
                val text = value.text
                if (text.none { it.isISOControl() }) {
                    name = if (value.composition == null && text.codePointCount(0, text.length) > 5) {
                        val end = text.offsetByCodePoints(0, 5)
                        TextFieldValue(text.substring(0, end), TextRange(end))
                    } else value
                }
            }, modifier = modifier, label = { Text("名称 · 最多 5 个字") }, singleLine = true, enabled = !saving,
            keyboardOptions = KeyboardOptions(imeAction = ImeAction.Done),
            keyboardActions = KeyboardActions(onDone = { focus.clearFocus() }),
        )
    }
    Surface(Modifier.fillMaxSize()) {
        BoxWithConstraints(Modifier.padding(horizontal = 10.dp)) {
            val wide = maxWidth >= 560.dp
            val rows = if (wide) pcRows else compactRows
            val height = ((maxHeight - if (wide) 148.dp else 196.dp) / rows.size).coerceIn(34.dp, 54.dp)
            Column(Modifier.fillMaxSize().verticalScroll(rememberScrollState())) {
                Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                    TextButton(onClick = cancel, enabled = !saving) { Text("取消", color = palette.secondary) }
                    Spacer(Modifier.weight(1f))
                    Text("按键编辑", style = MaterialTheme.typography.titleMedium)
                    Spacer(Modifier.weight(1f))
                    Button(onClick = { save(keys, name.text) }, enabled = ready) { Text("保存") }
                }
                if (wide) {
                    Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(16.dp)) {
                        combo(Modifier.weight(1f))
                        label(Modifier.weight(1f))
                    }
                } else {
                    combo(Modifier.fillMaxWidth())
                    label(Modifier.fillMaxWidth())
                }
                val hint = error.ifEmpty { warning }.ifEmpty { if (keys.isEmpty()) "" else invalid.orEmpty() }
                Text(hint.ifEmpty { "最多 4 个按键 · 再次点按可取消选择" }, Modifier.padding(vertical = 5.dp),
                    fontSize = 12.sp, color = if (hint.isEmpty()) palette.onSurfaceVariant else palette.error)
                for (row in rows) {
                    Row(Modifier.fillMaxWidth()) {
                        for (key in row) {
                            val weight = when {
                                key == "Space" -> 3f
                                key.length >= 8 -> 2.5f
                                key.length >= 4 -> 1.65f
                                else -> 1f
                            }
                            KeyCap(key, Modifier.weight(weight).height(height), !saving, key in keys) {
                                focus.clearFocus()
                                warning = ""
                                when {
                                    key == ShortcutBar.CAPS -> warning = "不能发送锁定键，大小写仅可在本地切换"
                                    key in keys -> keys = keys - key
                                    keys.size >= 4 -> warning = "最多选择 4 个按键"
                                    else -> keys = ShortcutBar.ordered(keys + key)
                                }
                            }
                        }
                    }
                }
            }
        }
    }
}
