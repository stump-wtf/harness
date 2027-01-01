package main

// Governing: SPEC-0001 REQ "State Presentation" (paired glyph + adaptive
// color across every CLI surface — color is decorative, the glyph carries
// meaning, so a mono terminal still reads); ADR-0001 (Charmbracelet stack:
// lipgloss + theme own the visual language). This file is the shared table
// renderer used by `list`, `describe`, `profiles`, and
// `doctor` so every CLI table looks like one product: bold header, rounded
// separator rules, colored cells when on a TTY, plain text otherwise.
//
// The table uses lipgloss.Width-based cells rather than text/tabwriter:
// tabwriter counts bytes, so ANSI-styled cells (colored state glyphs, mint
// "yes", etc.) misalign. lipgloss applies padding to the *visible* width
// after rendering color, so columns line up regardless of styling.

import (
	"fmt"
	"image/color"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"golang.org/x/term"

	"github.com/stump-wtf/harness/internal/cliui"
	"github.com/stump-wtf/harness/internal/core"
	"github.com/stump-wtf/harness/internal/protocol"
	"github.com/stump-wtf/harness/internal/schedfmt"
	"github.com/stump-wtf/harness/internal/tui/theme"
)

// Table sizing. The table targets tableWidthRatio of the terminal window
// (clamped to [minTableWidth, maxTableWidth]) so it fills more of a wide
// terminal instead of hugging the left 80 columns. When the writer isn't a
// TTY (piped, test buffer) we fall back to defaultTableWidth — the
// historical constant that also matches the styled error/warn/info/success
// box width so a `list` next to a `doctor` report reads as one surface.
const (
	defaultTableWidth = 80
	tableWidthRatio   = 0.8
	minTableWidth     = 60
	maxTableWidth     = 160
	// maxNameWidth caps how wide the NAME column may grow to fit the longest
	// harness name. NAME is never truncated (it is the harness's identity),
	// but an unbounded name would starve every other column; beyond this cap
	// the name wraps onto continuation lines instead of being cut.
	maxNameWidth = 40
	// minNameWidth is the floor NAME may be squeezed to when the budget can't
	// seat both the measured name and a usable wrap column. Squeezing NAME is
	// safe precisely because it wraps rather than truncates: the cost is
	// continuation lines, never characters, so the name stays whole.
	minNameWidth = 12
	// minFlexWidth is the width a wrap column (DESCRIPTION/DETAIL/VALUE) is
	// squeezed toward before NAME gives ground. It is a target, not a
	// guarantee — on a genuinely narrow terminal a flex column ends up
	// narrower, but never non-positive (see defaultColumnWidths).
	minFlexWidth = 12
)

// colSep is the visible-space separator inserted between cells on a row.
const colSep = "  "

// resolveTableWidth returns the column budget for a table writing to w.
// When w is a terminal, the budget is 80% of its column count, clamped to
// [minTableWidth, maxTableWidth]; otherwise (pipe, file, test buffer) it's
// defaultTableWidth. This is the same shape of policy cliui.blockWidth
// applies to the styled error box, kept separate because tables can grow
// wider than the error box.
func resolveTableWidth(w io.Writer) int {
	if f, ok := w.(*os.File); ok {
		if tw, _, err := term.GetSize(int(f.Fd())); err == nil && tw > 0 {
			target := int(float64(tw) * tableWidthRatio)
			if target < minTableWidth {
				return minTableWidth
			}
			if target > maxTableWidth {
				return maxTableWidth
			}
			return target
		}
	}
	return defaultTableWidth
}

// renderedWidth returns the actual visible width of a rendered row for a
// table of nCols columns and cell-content budget budget: the cell budget
// plus the separators between cells. Separator rules are drawn to this
// width so they span the whole row (PR #23 nit: separator under-spanned
// data rows).
func renderedWidth(budget, nCols int) int {
	if nCols <= 1 {
		return budget
	}
	return budget + (len(colSep) * (nCols - 1))
}

// useColorFor reports whether w is a terminal we should style for and we're
// not in --json mode. Tables write to either stdout (list/describe/profiles/
// `daemon status`) or stderr (doctor); styling must key off the *actual*
// destination so `harness list | cat` doesn't leak ANSI into the pipe (stdout
// is now a pipe, not a TTY, even though stderr still is) and `harness list
// 2>/dev/null` keeps color on a real terminal. See M2 in PR #23 review.
func useColorFor(w io.Writer) bool {
	return !cliui.JSON() && cliui.WriterIsTTY(w)
}

// palette is the shared design palette, looked up once.
func palette() theme.Colors { return theme.Default().Colors() }

// Table is a tabular renderer with bold headers, separator rules, and
// ANSI-aware column alignment. The zero value is not usable; use NewTable.
type Table struct {
	w         io.Writer
	colored   bool
	pal       theme.Colors
	width     int        // cell-content budget for this table (resolved from writer's TTY size)
	headers   []string   // raw header labels; column count + fit/truncate policy key off these
	rows      []tableRow // queued rows (raw, unwrapped cells; laid out in Flush)
	widths    []int      // resolved per-column widths; computed lazily in Flush
	truncated []bool     // resolved per-column truncate policy; computed with widths
}

// tableRow is one queued output row. fullWidth rows span the entire
// table cell-content budget (t.width, single cell); normal rows have one
// cell per column. Cells are stored raw (unwrapped, unpadded); Flush
// resolves column widths — measuring the NAME column's content so a name is
// never cut — and only then wraps/pads.
type tableRow struct {
	fullWidth bool
	separator bool
	header    bool // bold every cell (the NewTable header row)
	cells     []string
}

// NewTable starts a table written to w. headers fixes the column count and
// the per-column fit/truncate policy. The cell-content budget is resolved
// from w's terminal size (~80% of the window, clamped) or falls back to
// defaultTableWidth when w isn't a TTY. Call Row any number of times, then
// Flush — column widths are resolved at Flush so the NAME column can size
// itself to the longest name in the data (never truncated; the DESCRIPTION
// column absorbs whatever budget remains and wraps).
func NewTable(w io.Writer, headers ...string) *Table {
	t := &Table{
		w:       w,
		colored: useColorFor(w),
		pal:     palette(),
		width:   resolveTableWidth(w),
		headers: append([]string(nil), headers...),
	}
	// Header row (raw labels) + the rule directly under it, so the table
	// reads as a header + body block (rounded separator rules per the file
	// docstring). Bold is applied at Flush once widths are known.
	t.rows = append(t.rows, tableRow{cells: append([]string(nil), headers...), header: true})
	t.Separator()
	return t
}

// defaultColumnWidths picks per-column widths that fit budget (the table's
// cell-content budget), and reports which columns should truncate (vs wrap)
// on overflow.
//
// NAME is special: it is the harness's identity, so it is NEVER truncated.
// Its width is measured from the longest name in the data (nameWidth,
// pre-computed by Flush across all rows, capped at maxNameWidth so one
// pathological name can't starve the table). If a name still exceeds the
// cap it wraps onto continuation lines rather than being cut — Flush joins
// wrapped cells line-wise per column, so a multi-line NAME no longer
// corrupts the row the way it would have under the old naive join (PR #23
// M1's original concern). The DESCRIPTION column absorbs whatever budget
// remains and wraps (long prose is the common case there), so when space is
// tight the description is sacrificed, never the name.
//
// "Sacrificed" has a floor, though: once the wrap columns are squeezed to
// minFlexWidth, NAME gives ground instead (down to minNameWidth) — squeezing
// a wrapping column costs continuation lines, but a non-positive one makes
// wrapWords emit the cell unwrapped and blows the row past the terminal
// width. No column is ever handed a width below 1.
//
// The other short known columns (STATE/ENABLED/RESTARTS/PID/FIELD/CHECK/
// STATUS/AUTOSTART) keep fixed budgets and truncate-with-ellipsis — they
// hold structured values where a cut is safe.
func defaultColumnWidths(headers []string, budget, nameWidth int) (widths []int, truncate []bool) {
	n := len(headers)
	if n == 0 {
		return nil, nil
	}
	// Fixed budgets for known short columns. Values are visible-cell counts.
	// NAME is deliberately absent: its width comes from the measured
	// nameWidth, and it wraps (truncate stays false) so it is never cut.
	fixed := map[string]int{
		"STATE":   12,
		"ENABLED": 9,
		// Wide enough for the longest cadence the labeller produces with a
		// zone suffix ("Mondays 09:00 UTC" is 17); a rawer expression still
		// truncates, and `describe` has it whole.
		"SCHEDULE":  18,
		"NEXT":      10,
		"RESTARTS":  9,
		"FIELD":     12,
		"CHECK":     12,
		"STATUS":    10,
		"AUTOSTART": 10,
		// The runs table (SPEC-0022 REQ-14): sized for their longest
		// values ("model_unattested" is 16, "Sep 24 15:04" 12, "autostart"
		// 9), so HARNESS keeps the rest of an 80-column terminal.
		"RUN":     5,
		"STARTED": 12,
		"TOOK":    7,
		"TRIGGER": 9,
		"OUTCOME": 16,
		"EXIT":    4,
		// `harness triggers` (#476): "down 10m", "5m ago", a count.
		"FOR":        9,
		"LAST EVENT": 10,
		"FIRED":      6,
		// `harness distill scan` (SPEC-0007): HEAD is git's twelve-character
		// abbreviation of a commit id and AUTHORED is yes or no, so the
		// workdir and the origin keep the width these would otherwise take.
		"HEAD":     12,
		"AUTHORED": 8,
	}
	widths = make([]int, n)
	truncate = make([]bool, n)
	used := 0
	nameIdx := -1
	for i, h := range headers {
		key := strings.ToUpper(strings.TrimSpace(h))
		if isIdentityHeader(key) {
			nameIdx = i
			// Fit the measured longest name, but never below the header
			// label and never above the cap.
			w := nameWidth
			if w < len("NAME") {
				w = len("NAME")
			}
			if w > maxNameWidth {
				w = maxNameWidth
			}
			widths[i] = w
			used += w
			continue
		}
		if w, ok := fixed[key]; ok {
			widths[i] = w
			truncate[i] = true
			used += w
		}
	}
	// Distribute the remainder evenly across the non-fixed (long-text)
	// columns. If every column was fixed, they're already set.
	flexCols := 0
	for i := range widths {
		if widths[i] == 0 {
			flexCols++
		}
	}
	// A wide NAME must not starve the wrap columns. At width <= 0 wrapWords
	// gives up and returns the cell unwrapped, so the row renders far past
	// the terminal width and destroys the alignment this table exists to
	// provide — on an 80-column terminal a 27-rune name left DESCRIPTION at
	// -2 and blew the row out to 113 columns. Reclaim the shortfall from
	// NAME first (it wraps, so it stays whole) before any flex column is
	// squeezed below minFlexWidth.
	if flexCols > 0 && nameIdx >= 0 {
		if short := flexCols*minFlexWidth - (budget - used); short > 0 {
			give := widths[nameIdx] - minNameWidth
			if give > short {
				give = short
			}
			if give > 0 {
				widths[nameIdx] -= give
				used -= give
			}
		}
	}
	rest := budget - used
	if flexCols > 0 {
		per := rest / flexCols
		// Never hand out a non-positive width: a terminal narrow enough to
		// force that is better served by a cramped-but-wrapping column than
		// by a row that overflows.
		if per < 1 {
			per = 1
		}
		last := -1
		for i := range widths {
			if widths[i] == 0 {
				widths[i] = per
				last = i
			}
		}
		// Hand the indivisible remainder to the last flex column — only on a
		// genuine surplus, so the floor above is never clawed back, and to a
		// flex column rather than blindly to widths[n-1] (which may be a
		// fixed column when DESCRIPTION isn't last).
		if rem := rest - per*flexCols; rem > 0 && last >= 0 {
			widths[last] += rem
		}
	}
	// Fallback: if all columns were "flex" (unknown headers), use even split.
	if used == 0 {
		base := budget / n
		for i := range widths {
			widths[i] = base
		}
		widths[n-1] = budget - base*(n-1)
	}
	return widths, truncate
}

// Separator queues a horizontal rule sized to the table's rendered row
// width (cell budget + inter-cell separators), so it spans the whole row
// rather than under-spanning (PR #23 nit).
// The rule itself is sized in Flush, not here: every other row now resolves
// its layout at flush time, and a rule measured at queue time would silently
// disagree with the rows around it if the budget were ever set after the
// first Separator (NewTable queues one).
func (t *Table) Separator() {
	t.rows = append(t.rows, tableRow{separator: true})
}

// Row queues one data row. Cells are stored raw; Flush resolves the column
// widths (measuring NAME content) and then lays each cell out — truncating
// with an ellipsis in a fixed/structured column (STATE, ENABLED, …) or
// wrapping onto continuation lines in a fit/wrap column (NAME, DESCRIPTION,
// DETAIL, VALUE), with continuation text aligned under the column's left
// edge.
func (t *Table) Row(cells ...string) {
	raw := make([]string, len(t.headers))
	for i := range t.headers {
		if i < len(cells) {
			raw[i] = cells[i]
		}
	}
	t.rows = append(t.rows, tableRow{cells: raw})
}

// RowFull queues one row whose content spans the full table width (useful
// for summary/tally rows). label is left-aligned in the first column; value
// spans the remainder. Pass empty label for a full-width single cell. Both
// cells wrap on overflow (RowFull is used for prose/tally, not structured
// identifiers).
func (t *Table) RowFull(label, value string) {
	t.rows = append(t.rows, tableRow{fullWidth: true, cells: []string{label, value}})
}

// wrapCell renders c into width visible columns. When truncate is true, an
// over-long cell is cut to width-1 cells and suffixed with "…"; when false,
// the cell wraps onto continuation lines joined by "\n" (the caller, Flush,
// re-indents continuation lines under the column's left edge).
func (t *Table) wrapCell(c string, width int, truncate bool) string {
	if lipgloss.Width(c) <= width {
		// Pad short content to width so it aligns in the row.
		return lipgloss.NewStyle().Width(width).Render(c)
	}
	if truncate {
		return lipgloss.NewStyle().Width(width).Render(truncateCell(c, width))
	}
	return strings.Join(wrapWords(c, width), "\n")
}

// truncateCell returns the longest prefix of c whose visible width is <=
// width-1, followed by "…". ANSI escapes in c are preserved (they don't
// count toward visible width). Widths <= 1 just return the ellipsis.
func truncateCell(c string, width int) string {
	if width <= 1 {
		if width == 1 {
			return "…"
		}
		return c
	}
	target := width - 1
	var b strings.Builder
	for _, r := range c {
		next := b.String() + string(r)
		if lipgloss.Width(next) > target {
			break
		}
		b.WriteRune(r)
	}
	return b.String() + "…"
}

// wrapWords splits s into lines no wider than width visible cells, breaking
// on spaces. ANSI escapes are preserved (they don't count toward visible
// width). A single word longer than width is hard-broken at the boundary.
func wrapWords(s string, width int) []string {
	if width < 1 {
		return []string{s}
	}
	var (
		out  []string
		line strings.Builder
	)
	fields := strings.Fields(s)
	for _, word := range fields {
		// Hard-break an over-long word.
		for lipgloss.Width(word) > width {
			if line.Len() > 0 {
				out = append(out, line.String())
				line.Reset()
			}
			// Trim word to width visible cells. We don't have a clean
			// ANSI-aware truncator here, so byte-trim and accept that a
			// multi-byte glyph at the cut is unlikely (Latin-1 paths).
			cut := truncateVisible(word, width)
			out = append(out, cut)
			word = word[len(cut):]
		}
		if line.Len() == 0 {
			line.WriteString(word)
			continue
		}
		// " " + word would overflow; start a new line.
		if lipgloss.Width(line.String())+1+lipgloss.Width(word) > width {
			out = append(out, line.String())
			line.Reset()
			line.WriteString(word)
		} else {
			line.WriteByte(' ')
			line.WriteString(word)
		}
	}
	if line.Len() > 0 {
		out = append(out, line.String())
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

// truncateVisible returns the longest prefix of s whose visible width is
// <= width. Used by wrapWords for hard-breaking over-long words.
func truncateVisible(s string, width int) string {
	var b strings.Builder
	for _, r := range s {
		b.WriteRune(r)
		if lipgloss.Width(b.String()) > width {
			// Back up one rune.
			cur := b.String()
			_, sz := utf8.DecodeLastRuneInString(cur)
			return cur[:len(cur)-sz]
		}
	}
	return b.String()
}

// Flush renders all queued rows to the writer. It first resolves the column
// widths: the NAME column is measured from the longest name across every
// queued row (capped at maxNameWidth) so a name is never cut, and the
// remaining budget is split across the fixed and flex columns
// (defaultColumnWidths). Each cell is then laid out — truncated in a
// fixed/structured column, wrapped in a fit/wrap column — and padded to its
// column width via lipgloss.Width; when a cell wraps to multiple lines the
// row expands so continuation text aligns under its own column's left edge.
func (t *Table) Flush() error {
	t.resolveWidths()
	var b strings.Builder
	for _, row := range t.rows {
		if row.separator {
			b.WriteString(strings.Repeat("─", renderedWidth(t.width, len(t.headers))))
			b.WriteByte('\n')
			continue
		}
		if row.fullWidth {
			// Full-width row: cells are [label, value] (label may be "").
			// Wrap to the full budget, then join label+value with colSep.
			label, value := row.cells[0], row.cells[1]
			var out string
			if label == "" {
				out = t.wrapCell(value, t.width, false)
			} else {
				labelW := 0
				if len(t.widths) > 0 {
					labelW = t.widths[0]
				}
				out = strings.Join([]string{
					t.wrapCell(label, labelW, false),
					t.wrapCell(value, t.width-labelW, false),
				}, colSep)
			}
			for ln, line := range strings.Split(out, "\n") {
				if ln > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(line)
			}
			b.WriteByte('\n')
			continue
		}
		// Normal multi-column row. Lay out each cell (truncate or wrap +
		// bold for the header), split into lines, and emit maxLines output
		// lines so continuation text aligns under its own column.
		cellLines := make([][]string, len(row.cells))
		maxLines := 1
		for i, cell := range row.cells {
			w := t.colWidth(i)
			trunc := i < len(t.truncated) && t.truncated[i]
			if row.header {
				cell = t.bold(cell)
				trunc = true // headers never wrap
			}
			lines := strings.Split(t.wrapCell(cell, w, trunc), "\n")
			cellLines[i] = lines
			if len(lines) > maxLines {
				maxLines = len(lines)
			}
		}
		for ln := 0; ln < maxLines; ln++ {
			parts := make([]string, len(row.cells))
			for i := range row.cells {
				w := t.colWidth(i)
				if ln < len(cellLines[i]) {
					parts[i] = lipgloss.NewStyle().Width(w).Render(cellLines[i][ln])
				} else {
					parts[i] = strings.Repeat(" ", w)
				}
			}
			b.WriteString(strings.Join(parts, colSep))
			b.WriteByte('\n')
		}
	}
	_, err := io.WriteString(t.w, b.String())
	return err
}

// colWidth returns column i's resolved width (falling back to the table
// budget when out of range).
func (t *Table) colWidth(i int) int {
	if i < len(t.widths) {
		return t.widths[i]
	}
	return t.width
}

// resolveWidths measures the NAME column's content across every queued row
// and computes the final per-column widths and truncate policy. It is
// idempotent (a second call is a no-op), so a Table can be flushed once.
func (t *Table) resolveWidths() {
	if t.widths != nil {
		return
	}
	// The NAME column fits the longest name in the data. Bold styling on the
	// header adds escape sequences, so measure the raw label, not the styled
	// form; lipgloss.Width is ANSI-aware, but the raw header is unstyled here
	// anyway.
	nameW := 0
	nameIdx := -1
	for i, h := range t.headers {
		if isIdentityHeader(strings.ToUpper(strings.TrimSpace(h))) {
			nameIdx = i
			break
		}
	}
	if nameIdx >= 0 {
		for _, row := range t.rows {
			if row.separator || row.fullWidth {
				continue
			}
			if nameIdx < len(row.cells) {
				if w := lipgloss.Width(row.cells[nameIdx]); w > nameW {
					nameW = w
				}
			}
		}
	}
	t.widths, t.truncated = defaultColumnWidths(t.headers, t.width, nameW)
}

// isIdentityHeader reports whether an (upper-cased) header names the row's
// identity column: NAME for a harness, SOURCE for a trigger source (#476).
// That column is measured from the data and never truncated, because a cut
// identity is a row nobody can act on.
func isIdentityHeader(key string) bool { return key == "NAME" || key == "SOURCE" }

// bold renders s bold in the foreground color when coloring is on.
func (t *Table) bold(s string) string {
	if !t.colored {
		return s
	}
	return lipgloss.NewStyle().Foreground(t.pal.Fg).Bold(true).Render(s)
}

// --- cell helpers (not methods; usable inline in Row calls) ----------------

// --- cell helpers (methods on Table so they consult t.colored, which is ---
// --- keyed off the table's actual writer — see useColorFor, PR #23 M2). ---

// stateCell renders "● running" in the state's palette color (paired glyph +
// label per SPEC-0001). The glyph always accompanies the color so a mono
// terminal that drops the color still fully conveys the state. A non-empty
// schedule swaps the state glyph for a clock so a scheduled harness is
// legible as such at a glance.
//
// A scheduled harness that is stopped reads as "armed" in amber rather than
// "stopped" in pink: it is loaded and waiting to fire, not switched off, and
// the stopped color is deliberately warm enough to draw the eye (schedfmt).
//
// held and closing carry a gated harness's operating-hours state (SPEC-0012
// REQ "Operating Hours Visibility"): held recolors/relabels exactly like
// scheduled-armed (amber, "off-hours" instead of "stopped"), and closing —
// which outranks it — recolors to the transient-state cyan and relabels
// "closing". A scheduled harness is never gated (ADR-0019 exclusions), so the
// two never compete for the same row. Callers with nothing to say about hours
// pass false, false.
//
// firing is schedfmt.Firing's key, not a bare schedule: a harness only trigger
// sources fire reads "armed" with the trigger glyph exactly as a scheduled one
// reads "armed" with the clock (SPEC-0014 REQ "Trigger Visibility").
//
// suppressed is the projection's schedule_suppressed: an operator stop is
// holding this harness's firings, so a harness that would read armed reads
// disarmed instead (stump.wtf/harness#786). The color stays amber either way —
// the harness is loaded, only its own initiative is paused — and the NEXT
// column carries the suppression phrasing (SPEC-0008 REQ "Schedule
// Visibility").
//
// Governing: ADR-0019, SPEC-0012 REQ "Operating Hours Visibility"; SPEC-0014
// REQ "Trigger Visibility".
func (t *Table) stateCell(state, firing string, held, closing, suppressed bool) string {
	s := core.State(state)
	glyph := schedfmt.Glyph(state, firing)
	label := schedfmt.StateLabel(state, firing, held, closing, suppressed)
	if !t.colored {
		return fmt.Sprintf("%s %s", glyph, label)
	}
	color := stateColor(s, t.pal)
	switch {
	case closing:
		color = t.pal.Cyan
	case schedfmt.IsOffHours(state, held):
		color = t.pal.Amber
	case schedfmt.IsArmed(state, firing):
		color = t.pal.Amber
	}
	return lipgloss.NewStyle().Foreground(color).Bold(true).
		Render(fmt.Sprintf("%s %s", glyph, label))
}

// scheduleCell renders the SCHEDULE column: the cadence an operator reads
// ("daily 09:00 UTC", "every 6h"), in cyan, falling back to the raw cron
// expression when it cannot be paraphrased — a schedule too irregular to
// name is exactly the one worth reading verbatim (SPEC-0008 REQ "Schedule
// Visibility"). A gated resident harness has no schedule (ADR-0019
// exclusions) — it shows its operating_hours expression instead, with a
// TZ=/CRON_TZ= prefix trimmed when it names the daemon's own zone
// (design.md § "Presentation reuses the schedule machinery"). A harness with
// neither gets an em dash, not a blank, so the column reads as "nothing
// scheduled" rather than "unknown".
func (t *Table) scheduleCell(schedule, operatingHours string) string {
	switch {
	case schedule != "":
		return t.cyanBold(schedfmt.LabelOrRaw(schedule))
	case operatingHours != "":
		return t.cyanBold(schedfmt.HoursExprLabel(operatingHours, schedfmt.DaemonZoneName()))
	}
	return "—"
}

// firingCell renders the SCHEDULE column for a whole harness: scheduleCell's
// cadence or hours window, and the trigger sources that fire it after that —
// "daily 09:00 UTC + webhook.ci", or just "webhook.ci" for a harness only its
// sources fire (SPEC-0014 REQ "Trigger Visibility": "shown as triggered, with
// its sources").
func (t *Table) firingCell(h protocol.HarnessInfo) string {
	refs := schedfmt.TriggersLabel(protocol.TriggerRefs(h.Triggers))
	switch {
	case refs == "":
		return t.scheduleCell(h.Schedule, h.OperatingHours)
	case h.Schedule == "":
		return t.cyanBold(refs)
	}
	return t.scheduleCell(h.Schedule, h.OperatingHours) + " + " + t.cyanBold(refs)
}

// nextRunCell renders the NEXT column: the countdown to the next firing
// ("in 2h", "due") for a scheduled one-shot, in accent. A gated resident
// harness shows its hours phrasing instead — "opens Mon 09:00", "closes
// 13:00", "lease until 21:00", or "stops by 13:15" — reusing the same column
// rather than adding one (#343; design.md § "Presentation reuses the
// schedule machinery"). Neither resolved yet, or neither applies, shows an
// em dash rather than a placeholder. A schedule an operator stop is
// suppressing shows the pause instead of a countdown: the firing it counts
// down to will not happen (stump.wtf/harness#786; SPEC-0008 REQ "Schedule
// Visibility").
func (t *Table) nextRunCell(h protocol.HarnessInfo) string {
	var s string
	switch {
	case h.ScheduleSuppressed:
		s = schedfmt.SuppressedNextLabel
	case h.Schedule != "":
		s = schedfmt.NextIn(h.NextRun)
	case h.OperatingHours != "":
		s = schedfmt.HoursNext(schedfmt.HoursHeld(h.HoldReasons), h.ClosingUntil != "", h.LeaseUntil, h.ClosingUntil, h.HoursNext)
	case len(h.Triggers) > 0:
		// No window to count down to: it fires when its source hears
		// something (SPEC-0014 REQ "Trigger Visibility").
		s = triggeredNext
	}
	if s == "" {
		return "—"
	}
	return t.accentBoldWords(s)
}

// triggeredNext is the NEXT cell of a harness only trigger sources fire.
const triggeredNext = "on event"

// stateGlyphOnly renders just the colored glyph for leading-column use.
func (t *Table) stateGlyphOnly(state string) string {
	s := core.State(state)
	glyph := schedfmt.Glyph(state, "")
	if !t.colored {
		return glyph
	}
	return lipgloss.NewStyle().Foreground(stateColor(s, t.pal)).Render(glyph)
}

// enabledCell renders "yes" in mint when enabled, "no" in dim when not.
func (t *Table) enabledCell(on bool) string {
	if on {
		return t.mintBold("yes")
	}
	return t.dimPlain("no")
}

// flappingCell renders the flapping flag with a warning glyph when true.
func (t *Table) flappingCell(on bool) string {
	if on {
		return t.amberBold("⚠ flapping")
	}
	return t.dimPlain("no")
}

// yesno returns "yes" or "no" — the plain-text form used by callers that
// don't want styling.
func yesno(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// --- low-level styled primitives (methods on Table; consult t.colored) -----

func (t *Table) mintBold(s string) string {
	if !t.colored {
		return s
	}
	return lipgloss.NewStyle().Foreground(t.pal.Mint).Bold(true).Render(s)
}

func (t *Table) dimPlain(s string) string {
	if !t.colored {
		return s
	}
	return lipgloss.NewStyle().Foreground(t.pal.Dim).Render(s)
}

func (t *Table) faintPlain(s string) string {
	if !t.colored {
		return s
	}
	return lipgloss.NewStyle().Foreground(t.pal.Faint).Render(s)
}

func (t *Table) amberBold(s string) string {
	if !t.colored {
		return s
	}
	return lipgloss.NewStyle().Foreground(t.pal.Amber).Bold(true).Render(s)
}

func (t *Table) accentBold(s string) string {
	if !t.colored {
		return s
	}
	return lipgloss.NewStyle().Foreground(t.pal.Accent).Bold(true).Render(s)
}

func (t *Table) cyanBold(s string) string {
	if !t.colored {
		return s
	}
	return lipgloss.NewStyle().Foreground(t.pal.Cyan).Bold(true).Render(s)
}

// cyanBoldWords styles each whitespace-separated word of s independently in
// cyan bold, for schedule labels that land in the wrapping DESCRIPTION
// column. Same per-word strategy as accentBoldWords — see that function's
// doc for why.
func (t *Table) cyanBoldWords(s string) string {
	if !t.colored {
		return s
	}
	words := strings.Fields(s)
	for i, w := range words {
		words[i] = t.cyanBold(w)
	}
	return strings.Join(words, " ")
}

// accentBoldWords styles each whitespace-separated word of s independently,
// for content that lands in a WRAPPING column.
//
// DESCRIPTION is the one flex column, and wrapWords breaks it on spaces with
// no notion of style spans. Styling "in 1h30m" as a single run puts the
// opening escape on one line and its reset on the next whenever the break
// falls between the two words — the attribute then bleeds past the row on a
// color terminal, since nothing closes it before the line ends. Styling per
// word keeps every rendered line self-contained wherever the break lands.
func (t *Table) accentBoldWords(s string) string {
	if !t.colored {
		return s
	}
	words := strings.Fields(s)
	for i, w := range words {
		words[i] = t.accentBold(w)
	}
	return strings.Join(words, " ")
}

func (t *Table) dimItalic(s string) string {
	if !t.colored {
		return s
	}
	return lipgloss.NewStyle().Foreground(t.pal.Dim).Italic(true).Render(s)
}

// stateColor maps a core.State to its palette color (running→mint,
// degraded→amber, transient→cyan, stopped→pink, failed→coral). Stopped is
// pink (a warm/red-family hue) rather than dim so a stopped harness draws
// the eye to its state at a glance, like running/degraded/failed do; the
// glyph (○ vs ✖) still distinguishes it from failed. Mirrors
// theme.stateColor so the CLI and TUI never diverge.
func stateColor(s core.State, pal theme.Colors) color.Color {
	switch s {
	case core.StateRunning:
		return pal.Mint
	case core.StateDegraded:
		return pal.Amber
	case core.StateStarting, core.StateRestarting, core.StateStopping:
		return pal.Cyan
	case core.StateStopped:
		return pal.Pink
	case core.StateFailed:
		return pal.Coral
	default:
		return pal.Fg
	}
}
