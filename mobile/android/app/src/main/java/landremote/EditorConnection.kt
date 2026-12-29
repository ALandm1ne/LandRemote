package landremote

import android.content.Context
import android.graphics.Color
import android.os.Build
import android.text.Editable
import android.text.InputFilter
import android.text.InputType
import android.text.TextWatcher
import android.view.KeyEvent
import android.view.View
import android.view.inputmethod.BaseInputConnection
import android.view.inputmethod.EditorInfo
import android.view.inputmethod.InputConnection
import android.view.inputmethod.InputConnectionWrapper
import android.view.inputmethod.TextAttribute
import android.widget.Button
import android.widget.TextView
import android.view.inputmethod.InputMethodManager
import android.widget.EditText
import android.widget.LinearLayout
import kotlin.math.roundToInt

/**
 * A local-only control for a separately approved text target. The read-only viewer
 * never mounts it. Construct a fresh bar for each binding, and revoke on any loss.
 */
class EditorBar(
    context: Context, private val state: LocalEditor, private val onClose: () -> Unit,
    onFrozen: (LocalEditor.Frozen) -> Unit,
) : LinearLayout(context) {
    private var enabledForSend = true
    private var detached = false
    private val counter = TextView(context)
    private var connection: EditorConnection? = null
    private var preview: LocalEditor.Preview? = null
    private val send = Button(context)
    private val field = object : EditText(context) {
        override fun onCreateInputConnection(outAttrs: EditorInfo): InputConnection? {
            if (!state.editing) return null
            // Never inherit a previous input connection's text, batch or callbacks.
            if (connection != null) {
                revoke()
                return null
            }
            val native = super.onCreateInputConnection(outAttrs) ?: return null
            val fresh = if (Build.VERSION.SDK_INT >= 33) {
                AttributedConnection(native, this, state, ::sync, ::revoke)
            } else {
                EditorConnection(native, this, state, ::sync, ::revoke)
            }
            connection = fresh
            return fresh
        }

        override fun onTextContextMenuItem(id: Int): Boolean = false
    }

    init {
        val target = (48 * resources.displayMetrics.density).roundToInt()
        check(state.editing)
        state.onRetired = ::clearField
        orientation = VERTICAL
        setBackgroundColor(Color.rgb(16, 24, 45))
        setPadding(target / 4, target / 8, target / 4, target / 8)
        isSaveEnabled = false
        importantForAutofill = View.IMPORTANT_FOR_AUTOFILL_NO_EXCLUDE_DESCENDANTS
        field.apply {
            isSaveEnabled = false
            isLongClickable = false
            setSingleLine(true)
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
            imeOptions = EditorInfo.IME_ACTION_DONE or EditorInfo.IME_FLAG_NO_PERSONALIZED_LEARNING or
                EditorInfo.IME_FLAG_NO_EXTRACT_UI or EditorInfo.IME_FLAG_NO_FULLSCREEN
            hint = "本地草稿 · 发送后才提交"
            setTextColor(Color.WHITE)
            setHintTextColor(Color.rgb(154, 159, 168))
            minimumHeight = target
            filters = arrayOf(InputFilter { _, start, end, dest, from, to ->
                val size = dest.length.toLong() - (to - from) + (end - start)
                if (size > LocalEditor.MAX_CONTEXT) dest.subSequence(from, to) else null
            })
            setOnEditorActionListener { _, _, _ -> true }
            setOnFocusChangeListener { _, focused -> if (!focused) revoke() }
            addTextChangedListener(object : TextWatcher {
                override fun beforeTextChanged(s: CharSequence?, start: Int, count: Int, after: Int) = Unit
                override fun onTextChanged(s: CharSequence?, start: Int, before: Int, count: Int) = Unit
                override fun afterTextChanged(s: Editable?) {
                    if (state.editing) sync()
                }
            })
        }
        send.apply {
            text = "发送文字"
            setTextColor(Color.WHITE)
            setBackgroundColor(Color.rgb(0, 47, 167))
            minimumHeight = target
            minimumWidth = target
            isEnabled = false
            setOnClickListener {
                if (!enabledForSend) return@setOnClickListener
                val visible = preview ?: return@setOnClickListener
                sync() // A span change can occur without a TextWatcher notification.
                val frozen = state.freeze(visible) ?: return@setOnClickListener
                isEnabled = false
                preview = null
                field.text.clear()
                onFrozen(frozen)
            }
        }
        addView(TextView(context).apply {
            text = "已确认远端输入位置 · 焦点可能改变，请勿输入敏感信息。离开将清空草稿。"
            setTextColor(Color.WHITE)
            textSize = 13f
        })
        addView(LinearLayout(context).apply {
            addView(field, LayoutParams(0, LayoutParams.WRAP_CONTENT, 1f))
            addView(send, LayoutParams(LayoutParams.WRAP_CONTENT, LayoutParams.WRAP_CONTENT))
        })
        counter.setTextColor(Color.rgb(166, 191, 255))
        counter.textSize = 12f
        addView(counter)
        sync()
    }

    override fun onAttachedToWindow() {
        super.onAttachedToWindow()
        field.post {
            if (state.editing && !detached && field.requestFocus()) {
                context.getSystemService(InputMethodManager::class.java)?.showSoftInput(field, InputMethodManager.SHOW_IMPLICIT)
            }
        }
    }

    fun allowSend(allowed: Boolean) {
        enabledForSend = allowed
        send.isEnabled = allowed && preview != null
    }

    private fun sync() {
        preview = null
        send.isEnabled = false
        if (state.batchDepth != 0 || !state.editing) return
        val value = field.text
        val marked = BaseInputConnection.getComposingSpanStart(value) >= 0 ||
            BaseInputConnection.getComposingSpanEnd(value) >= 0
        if (!state.update(value.toString(), marked)) {
            revoke()
            return
        }
        preview = state.preview()
        send.isEnabled = enabledForSend && preview != null
        val units = 64 - value.length
        val bytes = 256 - value.toString().toByteArray(Charsets.UTF_8).size
        val status = when {
            marked -> "组词中，请先确认候选词"
            units < 0 || bytes < 0 -> "文字过长，请缩短"
            value.isNotEmpty() && preview == null -> "请检查文字内容"
            else -> "本地预览"
        }
        counter.text = "$status · 剩余 $units 个 UTF-16 单元 · $bytes 字节"
    }

    fun revoke() {
        if (detached || state.phase == LocalEditor.Phase.Preparing || state.phase == LocalEditor.Phase.Sent) return
        state.revoke()
        onClose()
    }

    private fun clearField() {
        if (detached) return
        detached = true
        preview = null
        send.isEnabled = false
        val old = connection
        connection = null
        old?.detach()
        field.text.clear()
        field.isEnabled = false
        windowToken?.let { context.getSystemService(InputMethodManager::class.java)?.hideSoftInputFromWindow(it, 0) }
    }

    override fun onWindowFocusChanged(hasWindowFocus: Boolean) {
        if (!hasWindowFocus) revoke()
        super.onWindowFocusChanged(hasWindowFocus)
    }

    override fun onDetachedFromWindow() {
        revoke()
        state.onRetired = null
        clearField()
        super.onDetachedFromWindow()
    }
}

/** Retain Android's selection, composing spans, cursor positioning and scalar deletion semantics. */
internal open class EditorConnection(
    native: InputConnection,
    private val field: EditText,
    private val editor: LocalEditor,
    private val changed: () -> Unit,
    private val revoke: () -> Unit,
) : InputConnectionWrapper(native, true) {
    private val generation = editor.editorGeneration
    private var detached = false

    private fun current() = !detached && editor.editorGeneration == generation

    fun detach() {
        if (detached) return
        detached = true
        super.closeConnection()
        // A late, inherited InputConnection method must never reach the real Editable.
        setTarget(BaseInputConnection(field, true))
    }

    override fun closeConnection() {
        if (current()) revoke()
    }

    private fun editable(): Boolean {
        if (!current()) return false
        if (editor.editing) return true
        revoke()
        return false
    }

    private fun validRange(start: Int, end: Int): Boolean {
        if (!editable()) return false
        if (start in 0..field.length() && end in 0..field.length()) return true
        revoke()
        return false
    }

    private fun fits(text: CharSequence): Boolean {
        if (!editable()) return false
        val start = BaseInputConnection.getComposingSpanStart(field.text)
        val end = BaseInputConnection.getComposingSpanEnd(field.text)
        val from = if (start < 0) field.selectionStart else start
        val to = if (end < 0) field.selectionEnd else end
        return validRange(from, to) &&
            text.length <= LocalEditor.MAX_CONTEXT - field.length() + kotlin.math.abs(to - from)
    }

    override fun beginBatchEdit(): Boolean {
        if (!editable()) return false
        if (!editor.beginBatchEdit() || !super.beginBatchEdit()) {
            revoke()
            return false
        }
        changed()
        return true
    }

    override fun endBatchEdit(): Boolean {
        if (!editable()) return false
        if (!editor.endBatchEdit()) {
            revoke()
            return false
        }
        // Android can return false for the successful outermost end.
        val result = super.endBatchEdit()
        changed()
        return result
    }

    override fun setSelection(start: Int, end: Int) =
        validRange(start, end) && super.setSelection(start, end)

    override fun setComposingRegion(start: Int, end: Int) =
        validRange(start, end) && super.setComposingRegion(start, end).also { changed() }

    override fun setComposingText(text: CharSequence, newCursorPosition: Int) =
        fits(text) && super.setComposingText(text, newCursorPosition).also { changed() }

    override fun finishComposingText() =
        editable() && super.finishComposingText().also { changed() }

    override fun commitText(text: CharSequence, newCursorPosition: Int) =
        fits(text) && super.commitText(text, newCursorPosition).also { changed() }

    private fun canDelete(before: Int, after: Int, scalars: Boolean): Boolean {
        if (!editable() || before < 0 || after < 0) return false
        val value = field.text
        var start = minOf(field.selectionStart, field.selectionEnd)
        var end = maxOf(field.selectionStart, field.selectionEnd)
        if (!validRange(start, end)) return false
        val composingStart = BaseInputConnection.getComposingSpanStart(value)
        val composingEnd = BaseInputConnection.getComposingSpanEnd(value)
        if (composingStart >= 0 && composingEnd >= 0) {
            start = minOf(start, composingStart)
            end = maxOf(end, composingEnd)
        }
        if (scalars) {
            return before <= Character.codePointCount(value, 0, start) &&
                after <= Character.codePointCount(value, end, value.length)
        }
        return before <= start && after <= value.length - end
    }

    override fun deleteSurroundingText(beforeLength: Int, afterLength: Int) =
        canDelete(beforeLength, afterLength, false) &&
            super.deleteSurroundingText(beforeLength, afterLength).also { changed() }

    override fun deleteSurroundingTextInCodePoints(beforeLength: Int, afterLength: Int) =
        canDelete(beforeLength, afterLength, true) &&
            super.deleteSurroundingTextInCodePoints(beforeLength, afterLength).also { changed() }

    override fun performEditorAction(editorAction: Int) = finishComposingText()
    override fun performContextMenuAction(id: Int) = false
    override fun sendKeyEvent(event: KeyEvent): Boolean = false
}

// The API 26–32 class need not resolve TextAttribute. Metadata is local and optional.
@android.annotation.TargetApi(33)
private class AttributedConnection(
    native: InputConnection, field: EditText, editor: LocalEditor,
    changed: () -> Unit, revoke: () -> Unit,
) : EditorConnection(native, field, editor, changed, revoke) {
    override fun setComposingRegion(start: Int, end: Int, textAttribute: TextAttribute?) =
        setComposingRegion(start, end)

    override fun setComposingText(text: CharSequence, newCursorPosition: Int, textAttribute: TextAttribute?) =
        setComposingText(text, newCursorPosition)

    override fun commitText(text: CharSequence, newCursorPosition: Int, textAttribute: TextAttribute?) =
        commitText(text, newCursorPosition)
}
