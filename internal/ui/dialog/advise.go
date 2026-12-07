package dialog

import (
	"strings"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/abbayosua/skynet/internal/ui/common"
	uv "github.com/charmbracelet/ultraviolet"
)

// AdviseID is the identifier for the advisor dialog.
const AdviseID = "advise"

// Advise asks for an optional focus before consulting the external advisor.
type Advise struct {
	com   *common.Common
	width int

	keyMap struct {
		Submit key.Binding
		Close  key.Binding
	}

	input textinput.Model
	help  help.Model
}

var _ Dialog = (*Advise)(nil)

// NewAdvise creates a new advisor dialog.
func NewAdvise(com *common.Common) (*Advise, tea.Cmd) {
	a := &Advise{
		com:   com,
		width: 60,
	}

	a.input = textinput.New()
	a.input.SetVirtualCursor(false)
	a.input.Placeholder = "Optional focus (blank = review session and next step)"
	a.input.SetStyles(com.Styles.TextInput)
	a.input.Focus()

	a.keyMap.Submit = key.NewBinding(
		key.WithKeys("enter"),
		key.WithHelp("enter", "ask advisor"),
	)
	closeKey := CloseKey
	closeKey.SetHelp("esc", "cancel")
	a.keyMap.Close = closeKey

	help := help.New()
	help.Styles = com.Styles.DialogHelpStyles()
	a.help = help

	return a, nil
}

// ID implements Dialog.
func (a *Advise) ID() string {
	return AdviseID
}

// HandleMsg implements Dialog.
func (a *Advise) HandleMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, a.keyMap.Close):
			return ActionClose{}
		case key.Matches(msg, a.keyMap.Submit):
			return ActionAdvise{Question: strings.TrimSpace(a.input.Value())}
		default:
			var cmd tea.Cmd
			a.input, cmd = a.input.Update(msg)
			return ActionCmd{Cmd: cmd}
		}
	case tea.PasteMsg:
		var cmd tea.Cmd
		a.input, cmd = a.input.Update(msg)
		return ActionCmd{Cmd: cmd}
	}
	return nil
}

// InitialCmd implements Dialog.
func (a *Advise) InitialCmd() tea.Cmd {
	return nil
}

// Cursor implements Dialog.
func (a *Advise) Cursor() *tea.Cursor {
	return InputCursor(a.com.Styles, a.input.Cursor())
}

// Draw implements Dialog.
func (a *Advise) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	rc := NewRenderContext(a.com.Styles, a.width)
	rc.Title = "opencode-advise"

	questionView := a.com.Styles.Dialog.InputPrompt.Render("Focus: " + a.input.View())
	rc.AddPart(questionView)
	rc.AddPart(a.com.Styles.Dialog.ListItem.InfoBlurred.Render("Consult the external opencode-lite CLI using this session transcript."))
	rc.Help = a.help.View(a)

	view := rc.Render()
	DrawCenterCursor(scr, area, view, a.Cursor())
	return a.Cursor()
}

// ShortHelp implements help.KeyMap.
func (a *Advise) ShortHelp() []key.Binding {
	return []key.Binding{a.keyMap.Submit, a.keyMap.Close}
}

// FullHelp implements help.KeyMap.
func (a *Advise) FullHelp() [][]key.Binding {
	return [][]key.Binding{{a.keyMap.Submit}, {a.keyMap.Close}}
}
