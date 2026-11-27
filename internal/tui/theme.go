package tui

import (
	"image/color"

	"charm.land/lipgloss/v2"
	"github.com/blairham/tuikit/theme"

	"github.com/jvinet/hangman/internal/highlight"
)

// The console keeps tuikit's k9s layout and takes its colors from mdterm's
// dark theme: Catppuccin Mocha, with mdterm's own grays for frames and
// rules. Each of k9s's saturated colors gives way to the pastel nearest its
// role: orange labels to peach, aqua and dodger blue to blue, fuchsia to
// mauve, yellow, red and green to Catppuccin's own.
var (
	colorCrust    = lipgloss.Color("#11111B") // the text on the cursor's row
	colorBase     = lipgloss.Color("#1E1E2E") // the background
	colorSurface0 = lipgloss.Color("#313244") // mdterm's rule above a heading
	colorSurface1 = lipgloss.Color("#45475A") // tuikit's selection, in its own widgets
	colorOverlay0 = lipgloss.Color("#6C7086") // mdterm's secondary text
	colorOverlay1 = lipgloss.Color("#7F849C") // mdterm's bullets: muted text
	colorSubtext0 = lipgloss.Color("#A6ADC8")
	colorText     = lipgloss.Color("#CDD6F4") // mdterm's text
	colorBlue     = lipgloss.Color("#89B4FA") // mdterm's headings, links and table headers
	colorSky      = lipgloss.Color("#89DCEB")
	colorTeal     = lipgloss.Color("#94E2D5")
	colorMauve    = lipgloss.Color("#CBA6F7") // mdterm's third-level headings
	colorPink     = lipgloss.Color("#F5C2E7")
	colorMaroon   = lipgloss.Color("#EBA0AC")
	colorRed      = lipgloss.Color("#F38BA8")
	colorPeach    = lipgloss.Color("#FAB387")
	colorYellow   = lipgloss.Color("#F9E2AF")
	colorGreen    = lipgloss.Color("#A6E3A1")
	colorQuote    = lipgloss.Color("#748FC4") // mdterm's blockquote bar
	colorFrame    = lipgloss.Color("#6C7086") // the frame around the list and the review
	colorMark     = lipgloss.Color("#8670A6") // mdterm's dimmed mauve before a third-level heading
)

// newTheme is tuikit's k9s theme in mdterm's colors.
func newTheme() theme.Theme {
	t := theme.Default()
	t.Bg = colorBase
	t.Border = colorBlue
	t.BorderFocus = colorFrame
	t.Accent = colorBlue
	t.AccentAlt = colorMauve
	t.AccentBold = colorPeach
	t.Logo = colorPeach
	t.Label = colorPeach
	t.Value = colorText
	t.Muted = colorOverlay1
	t.Prompt = colorPeach
	t.PromptText = colorBase
	t.Filter = colorTeal
	t.CommandBorder = colorSky
	t.InputText = colorText
	t.Suggestion = colorOverlay0
	t.Selection = colorSurface1
	t.SelectionText = colorText
	t.Mark = colorGreen
	t.MenuKey = colorBlue
	t.MenuNumKey = colorMauve
	t.MenuText = colorOverlay1
	t.TableText = colorText
	t.TableHeader = colorBlue
	t.LogText = colorText
	t.BreadcrumbBg = colorBlue
	t.BreadcrumbFg = colorBase
	t.BreadcrumbActive = colorPeach
	t.ChartPrimary = colorGreen
	t.ChartSecondary = colorPeach
	t.HelpTitle = colorMaroon
	t.HelpSection = colorGreen
	t.HelpDesc = colorSubtext0
	t.HelpBorder = colorBlue
	t.DialogText = colorSubtext0
	t.DialogButtonFocus = colorBlue
	t.DialogButtonFocusText = colorBase
	t.DialogLabel = colorText
	t.DialogField = colorText
	t.Status = theme.StatusColors{OK: colorGreen, Warn: colorYellow, Error: colorRed, Info: colorBlue}
	t.Rebuild()
	return t
}

// syntaxColors color a script the way Catppuccin colors code: keywords
// mauve, commands blue, strings green, comments a readable gray, variables
// pink, numbers peach, operators sky.
var syntaxColors = map[highlight.Class]color.Color{
	highlight.Keyword:  colorMauve,
	highlight.Command:  colorBlue,
	highlight.String:   colorGreen,
	highlight.Comment:  colorOverlay1,
	highlight.Variable: colorPink,
	highlight.Number:   colorPeach,
	highlight.Operator: colorSky,
}
