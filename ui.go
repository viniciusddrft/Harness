// Interface: o histórico rola normalmente no terminal; embaixo fica uma área viva
// (bloco em andamento, spinner, caixa de entrada ou diálogo) apagada e redesenhada a cada mudança.
package main

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"
)

const (
	reset  = "\x1b[0m"
	bold   = "\x1b[1m"
	dim    = "\x1b[38;2;153;153;153m"
	faint  = "\x1b[38;2;95;95;95m"
	accent = "\x1b[38;2;80;200;120m"
	blue   = "\x1b[38;2;177;185;249m"
	green  = "\x1b[38;2;78;186;101m"
	red    = "\x1b[38;2;255;107;128m"
	warn   = "\x1b[38;2;160;230;180m"
	purple = "\x1b[38;2;175;135;255m"
	teal   = "\x1b[38;2;92;190;178m"
	bgUser = "\x1b[48;2;55;55;55m"
	bgAdd  = "\x1b[48;2;34;92;43m"
	bgDel  = "\x1b[48;2;122;41;54m"
)

type key struct{ name, text string }

type dialog struct {
	title, body, question string
	opts                  []string
	sel                   int
}

type ui struct {
	tty   bool
	keys  chan key
	winch chan os.Signal

	buf   []rune
	pos   int
	hist  []string
	hi    int
	sug   int    // sugestão de /comando marcada
	label string // a entrada é uma pergunta nossa, não uma mensagem
	help  bool
	queue []string // mensagens enviadas enquanto o modelo trabalha

	live   func() string // bloco que se redesenha sozinho; vale mais que pend
	pend   string        // bloco em andamento, já formatado em linhas
	busy   string        // texto do spinner; "" = parado
	since  time.Time
	toks   int
	dlg    *dialog
	last   string // o que o Ctrl+O mostra
	quitAt time.Time
	keyAt  time.Time

	partial string // linha do modelo ainda incompleta
	md      struct {
		on, code, blank, mermaid bool
		table, src               []string // linhas de tabela | do diagrama, à espera do fim do bloco
	}

	drawn    []int // largura de cada linha viva na tela
	cur, col int
	shown    string
}

var commands = []struct{ name, desc string }{
	{"/model", "switch model"},
	{"/think", "set thinking level"},
	{"/advisor", "stronger model for advice or as supervisor, or ask it a question"},
	{"/verify", "set the project test command (off to disable)"},
	{"/resume", "open another conversation of this folder"},
	{"/undo", "undo the file edits of the last request"},
	{"/compact", "replace the conversation with a summary"},
	{"/new", "start a new conversation"},
	{"/help", "show shortcuts"},
	{"/quit", "exit"},
}

var helpLines = []string{
	"shift+tab   cycle ask → auto → plan",
	"esc         stop, keeping the conversation",
	"ctrl+o      show the last output in full",
	"alt+enter   new line",
	"↑ ↓         previous messages",
	"/           commands",
	"ctrl+d      exit",
	"AGENTS.md in the folder sets the project rules",
}

// ---------- terminal ----------

func ioctl(fd, req uintptr, arg unsafe.Pointer) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg)); e != 0 {
		return e
	}
	return nil
}

// size devolve a área útil: uma coluna a menos, para nada quebrar sozinho na borda.
func size() (w, h int) {
	var ws struct{ row, col, x, y uint16 }
	if ioctl(1, syscall.TIOCGWINSZ, unsafe.Pointer(&ws)) != nil || ws.col == 0 {
		return 99, 40
	}
	return max(int(ws.col)-1, 20), max(int(ws.row), 8)
}

// rawMode deixa o OPOST ligado: assim "\n" continua funcionando na saída.
func rawMode() (restore func(), err error) {
	var old syscall.Termios
	if err := ioctl(0, syscall.TCGETS, unsafe.Pointer(&old)); err != nil {
		return nil, err
	}
	n := old
	n.Iflag &^= syscall.ICRNL | syscall.IXON | syscall.ISTRIP
	n.Lflag &^= syscall.ECHO | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	n.Cc[syscall.VMIN], n.Cc[syscall.VTIME] = 1, 0
	fmt.Print("\x1b[?2004h")
	return func() {
		fmt.Print("\x1b[?2004l\x1b[?25h" + reset)
		ioctl(0, syscall.TCSETS, unsafe.Pointer(&old))
	}, ioctl(0, syscall.TCSETS, unsafe.Pointer(&n))
}

var (
	csi = map[string]string{"A": "up", "B": "down", "C": "right", "D": "left", "H": "home", "F": "end", "Z": "shift-tab", "3~": "del", "1~": "home", "4~": "end"}
	ctl = map[byte]string{1: "home", 3: "ctrl-c", 4: "eof", 5: "end", 8: "back", 9: "tab", 12: "ctrl-l", 13: "enter", 15: "ctrl-o", 21: "ctrl-u", 23: "ctrl-w", 127: "back"}
)

// parseKeys devolve as teclas completas e o resto que ainda precisa de mais bytes.
func parseKeys(b []byte) (ks []key, rest []byte) {
	for len(b) > 0 {
		switch c := b[0]; {
		case bytes.HasPrefix(b, []byte("\x1b[200~")): // colagem
			i := bytes.Index(b, []byte("\x1b[201~"))
			if i < 0 {
				return ks, b
			}
			t := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(b[6:i]))
			ks, b = append(ks, key{"text", clean(t)}), b[i+6:]
		case c == 0x1b && len(b) > 1 && (b[1] == '[' || b[1] == 'O'):
			i := 2
			for i < len(b) && (b[i] < 0x40 || b[i] > 0x7e) {
				i++
			}
			if i == len(b) {
				return ks, b
			}
			ks, b = append(ks, key{csi[string(b[2:i+1])], ""}), b[i+1:]
		case c == 0x1b && len(b) > 1 && b[1] == '\r': // Alt+Enter
			ks, b = append(ks, key{"text", "\n"}), b[2:]
		case c == 0x1b:
			ks, b = append(ks, key{"esc", ""}), b[1:]
		case c == '\n':
			ks, b = append(ks, key{"text", "\n"}), b[1:]
		case c < 0x20 || c == 0x7f:
			ks, b = append(ks, key{ctl[c], ""}), b[1:]
		default:
			if !utf8.FullRune(b) {
				return ks, b
			}
			r, n := utf8.DecodeRune(b)
			ks, b = append(ks, key{"text", string(r)}), b[n:]
		}
	}
	return ks, nil
}

func (a *app) readKeys() {
	var buf []byte
	tmp := make([]byte, 4096)
	for {
		n, err := os.Stdin.Read(tmp)
		if err != nil {
			for {
				a.keys <- key{name: "eof"}
			}
		}
		var ks []key
		ks, buf = parseKeys(append(buf, tmp[:n]...))
		for _, k := range ks {
			a.keys <- k
		}
	}
}

func stops(k key) bool { return k.name == "esc" || k.name == "ctrl-c" || k.name == "eof" }

// ---------- texto ----------

// clean impede que texto do modelo, da web ou de comandos controle o terminal.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || r == 0x200d:
			return r
		case r == '\r' || r == 0xfe0f: // FE0F muda a largura do emoji anterior
			return -1
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			return utf8.RuneError
		}
		return r
	}, s)
}

// rw é a largura do caractere em células. Na dúvida erra para mais, o que só quebra a linha antes.
func rw(r rune) int {
	switch {
	case r == 0x200d || unicode.In(r, unicode.Mn, unicode.Me):
		return 0
	case r >= 0x1100 && r <= 0x115f, r >= 0x2e80 && r <= 0xa4cf, r >= 0xac00 && r <= 0xd7a3, r >= 0xf900 && r <= 0xfaff,
		r >= 0xfe30 && r <= 0xfe6f, r >= 0xff00 && r <= 0xff60, r >= 0xffe0 && r <= 0xffe6, r >= 0x1f000 && r <= 0x1faff, r >= 0x20000,
		strings.ContainsRune("⌚⌛⏩⏪⏫⏬⏰⏳☔☕⚡⚽⚾⛄⛅⛔⛪⛵⛽✅✊✋✨❌❎❓❔❕❗➕➖➗⬛⬜⭐⭕", r):
		return 2
	}
	return 1
}

var reSGR = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func width(s string) (n int) {
	for _, r := range reSGR.ReplaceAllString(s, "") {
		n += rw(r)
	}
	return n
}

// cut encurta texto sem cores para caber em w células.
func cut(s string, w int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if width(s) <= w {
		return s
	}
	n := 0
	for i, r := range s {
		if n += rw(r); n > w-1 {
			return s[:i] + "…"
		}
	}
	return s
}

// wrap quebra em linhas de até w células, por palavra, levando as cores para a linha seguinte.
func wrap(s string, w int) (out []string) {
	w = max(w, 10)
	style := ""
	for _, l := range strings.Split(strings.ReplaceAll(s, "\t", "    "), "\n") {
		line, word, wordStyle := style, "", style
		lw, ww := 0, 0
		put := func() {
			if lw > 0 && lw+ww > w {
				out = append(out, strings.TrimRight(line, " ")+reset)
				line, lw = wordStyle, 0
			}
			line, lw, word, ww, wordStyle = line+word, lw+ww, "", 0, style
		}
		for l != "" {
			if loc := reSGR.FindStringIndex(l); loc != nil && loc[0] == 0 {
				e := l[:loc[1]]
				l = l[loc[1]:]
				if word += e; e == reset {
					style = ""
				} else {
					style += e
				}
				if ww == 0 {
					wordStyle = style
				}
				continue
			}
			r, n := utf8.DecodeRuneInString(l)
			l = l[n:]
			if r == ' ' {
				if put(); lw < w {
					line, lw = line+" ", lw+1
				}
				continue
			}
			if ww+rw(r) > w {
				put()
			}
			word, ww = word+string(r), ww+rw(r)
		}
		put()
		out = append(out, line+reset)
	}
	return out
}

func dur(d time.Duration) string {
	if s := int(d.Seconds()); s >= 60 {
		return fmt.Sprintf("%dm %02ds", s/60, s%60)
	} else {
		return fmt.Sprintf("%ds", s)
	}
}

// ---------- área viva ----------

var spinFrames = []rune("·✢✳✶✻✽✻✶✳✢")

func (a *app) view() (rows []string, cr, cc int) {
	w, h := size()
	var top, bot []string
	if a.live != nil {
		top = strings.Split(a.live(), "\n")
	} else if a.pend != "" {
		top = strings.Split(a.pend, "\n")
	}
	if a.busy != "" && a.dlg == nil {
		f := spinFrames[int(time.Since(a.since)/(120*time.Millisecond))%len(spinFrames)]
		info := dur(time.Since(a.since))
		if a.toks > 0 {
			info += fmt.Sprintf(" · ↓ %d tokens", a.toks)
		}
		top = append(top, "", fmt.Sprintf("%s%c %s…%s (%s · esc to stop)%s", accent, f, a.busy, dim, info, reset))
	}
	for _, q := range a.queue {
		top = append(top, faint+"  ❯ "+cut(q, w-16)+"  (queued)"+reset)
	}
	if a.dlg != nil {
		bot, cr = a.dlg.view(w)
	} else {
		bot, cr, cc = a.inputView(w, h)
	}
	top = append(top, "")
	if n := max(h-1-len(bot), 0); len(top) > n {
		top = top[len(top)-n:]
	}
	if n := h - 1; len(bot) > n { // terminal minúsculo: fica o fim, onde estão as opções
		bot, cr = bot[len(bot)-n:], max(cr-(len(bot)-n), 0)
	}
	return append(top, bot...), cr + len(top), cc
}

func (d *dialog) view(w int) (rows []string, sel int) {
	rows = append(rows, blue+strings.Repeat("─", w)+reset, " "+bold+blue+d.title+reset, "")
	if d.body != "" {
		for _, l := range wrap(clean(d.body), w-6) {
			rows = append(rows, "   "+l)
		}
		rows = append(rows, "")
	}
	rows = append(rows, " "+d.question)
	for i, o := range d.opts {
		l := fmt.Sprintf("   %d. %s", i+1, cut(clean(o), w-6))
		if i == d.sel {
			sel = len(rows)
			l = blue + " ❯ " + l[3:] + reset
		}
		rows = append(rows, l)
	}
	return append(rows, "", dim+" ↑↓ or number · Enter to confirm · Esc to cancel"+reset), sel
}

func (a *app) inputView(w, h int) (rows []string, cr, cc int) {
	lines, lw := []string{""}, 0
	for i, r := range append(slices.Clone(a.buf), ' ') {
		if r == '\t' {
			r = ' '
		}
		if r != '\n' && lw+rw(r) > w-3 {
			lines, lw = append(lines, ""), 0
		}
		if i == a.pos {
			cr, cc = len(lines)-1, lw+2
		}
		if i == len(a.buf) {
			break
		}
		if r == '\n' {
			lines, lw = append(lines, ""), 0
			continue
		}
		lines[len(lines)-1] += string(r)
		lw += rw(r)
	}
	lo := 0
	if n := max(h/3, 3); len(lines) > n { // texto longo: janela em volta do cursor
		lo = min(max(cr-n/2, 0), len(lines)-n)
		lines = lines[lo : lo+n]
	}
	cr -= lo
	rule := faint + strings.Repeat("─", w) + reset
	if a.label != "" {
		rows = append(rows, blue+strings.Repeat("─", w)+reset, " "+bold+a.label+reset)
	} else {
		rows = append(rows, rule)
	}
	cr += len(rows)
	for i, l := range lines {
		mark := "  "
		if i == 0 && lo == 0 {
			mark = "❯ "
		}
		if len(a.buf) == 0 && a.label == "" && len(a.msgs) == 0 {
			l = faint + "Ask anything, or / for commands" + reset
		}
		rows = append(rows, mark+l)
	}
	rows = append(rows, rule)
	return append(rows, a.footer(w)...), cr, cc
}

func (a *app) footer(w int) (rows []string) {
	if a.label != "" {
		return []string{dim + "  Enter to send · Esc to cancel" + reset}
	}
	if sug := a.suggest(); len(sug) > 0 {
		for i, n := range sug {
			l := cut(fmt.Sprintf("  %-10s %s", commands[n].name, commands[n].desc), w)
			if i == a.sug {
				l = blue + l
			} else {
				l = dim + l
			}
			rows = append(rows, l+reset)
		}
		return rows
	}
	if a.help {
		for _, l := range helpLines {
			rows = append(rows, dim+"  "+cut(l, w-2)+reset)
		}
		return rows
	}
	left := dim + "  ? for shortcuts · shift+tab to change mode" + reset
	switch {
	case time.Since(a.quitAt) < 2*time.Second:
		left = warn + "  Press Ctrl+C again to exit" + reset
	case a.mode == modeAuto:
		left = purple + "  ⏵⏵ auto mode" + dim + " (shift+tab to cycle)" + reset
	case a.mode == modePlan:
		left = teal + "  ⏸ plan mode" + dim + " (shift+tab to cycle)" + reset
	}
	var info []string
	if a.adv.super {
		info = append(info, "supervisor "+a.adv.model)
	}
	if a.nctx > 0 && a.used > 0 {
		info = append(info, fmt.Sprintf("%d%% context", 100*a.used/a.nctx))
	}
	if a.tps > 0 {
		info = append(info, fmt.Sprintf("%.0f t/s", a.tps))
	}
	for _, r := range [][]string{append([]string{a.model}, info...), info} { // em janela estreita o nome do modelo sai primeiro
		right := strings.Join(r, " · ")
		if n := w - width(left) - width(right); n > 1 {
			left += strings.Repeat(" ", n) + dim + right + reset
			break
		}
	}
	return []string{left}
}

// erase apaga a área viva; se a janela encolheu, conta as linhas que quebraram.
func (a *app) erase() string {
	if a.drawn == nil {
		return "\r"
	}
	w, _ := size()
	w++
	up := a.col / w
	for _, n := range a.drawn[:a.cur] {
		up += max(1, (n+w-1)/w)
	}
	if up > 0 {
		return fmt.Sprintf("\x1b[%dA\r\x1b[J", up)
	}
	return "\r\x1b[J"
}

func (a *app) draw() {
	if !a.tty {
		return
	}
	rows, cr, cc := a.view()
	w, _ := size()
	body := strings.Join(rows, "\r\n")
	if id := fmt.Sprint(w, cr, cc, a.dlg != nil, body); id == a.shown {
		return
	} else {
		defer func() { a.shown = id }()
	}
	s := "\x1b[?2026h\x1b[?25l" + a.erase() + body + "\r"
	if up := len(rows) - 1 - cr; up > 0 {
		s += fmt.Sprintf("\x1b[%dA", up)
	}
	if cc > 0 {
		s += fmt.Sprintf("\x1b[%dC", cc)
	}
	if a.dlg == nil {
		s += "\x1b[?25h"
	}
	os.Stdout.WriteString(s + "\x1b[?2026l")
	a.drawn, a.cur, a.col = nil, cr, cc
	for _, r := range rows {
		a.drawn = append(a.drawn, width(r))
	}
}

// emit grava texto pronto no histórico do terminal, acima da área viva.
func (a *app) emit(s string) {
	if !a.tty {
		fmt.Println(s)
		return
	}
	os.Stdout.WriteString("\x1b[?2026h" + a.erase() + s + reset + "\n")
	a.drawn, a.shown = nil, ""
	a.draw()
}

func (a *app) clear() {
	if a.tty {
		os.Stdout.WriteString(a.erase())
		a.drawn, a.shown = nil, ""
	}
}

// block grava um parágrafo com marcador e as linhas seguintes alinhadas.
func (a *app) block(first, rest, s string) {
	w, _ := size()
	for i, l := range wrap(s, w-width(rest)) {
		if i > 0 {
			first = rest
		}
		a.emit(first + l)
	}
}

func (a *app) say(sgr, format string, v ...any) {
	a.block("  ", "  ", sgr+clean(fmt.Sprintf(format, v...)))
}

func (a *app) userMsg(s string) {
	w, _ := size()
	a.emit("")
	for i, l := range wrap(clean(s), w-3) {
		mark := "  "
		if i == 0 {
			mark = "❯ "
		}
		l = mark + strings.TrimSuffix(l, reset)
		a.emit(bgUser + l + strings.Repeat(" ", max(w-width(l), 0)))
	}
}

func (a *app) banner() {
	w, _ := size()
	w = min(w, 64)
	row := func(s string) {
		a.emit(accent + "│ " + reset + s + strings.Repeat(" ", max(w-4-width(s), 0)) + accent + " │")
	}
	dir := a.cwd
	if under(dir, a.home) {
		dir = "~" + dir[len(a.home):]
	}
	m := a.model
	if a.nctx > 0 {
		m += fmt.Sprintf(" · %dk context", a.nctx/1024)
	}
	if a.agents != "" {
		m += " · AGENTS.md"
	}
	a.emit(accent + "╭" + strings.Repeat("─", w-2) + "╮")
	row(accent + "✻" + reset + bold + " harness" + reset)
	row("")
	row(dim + "  " + cut(m, w-6) + reset)
	row(dim + "  " + cut(dir, w-6) + reset)
	a.emit(accent + "╰" + strings.Repeat("─", w-2) + "╯")
}

// ---------- ferramentas na tela ----------

// toolHead é "● Nome(argumento)".
func toolHead(dot, name, arg string) string {
	w, _ := size()
	ls := wrap(bold+name+reset+"("+clean(arg)+")", w-3)
	if len(ls) > 8 {
		ls = append(ls[:8], dim+"…"+reset)
	}
	return "\n" + dot + "● " + reset + strings.Join(ls, "\n  ")
}

// result é o "⎿" embaixo da ferramenta, com até n linhas.
func (a *app) result(sgr, s string, n int) {
	w, _ := size()
	s = clean(strings.TrimRight(s, "\n "))
	ls := strings.Split(strings.ReplaceAll(s, "\t", "    "), "\n")
	a.last = s
	more := 0
	if len(ls) > n+1 { // não vale cortar uma linha só
		ls, more = ls[:n], len(ls)-n
	}
	for i, l := range ls {
		mark := "     "
		if i == 0 {
			mark = dim + "  ⎿  "
		}
		a.emit(mark + sgr + cut(l, w-6))
	}
	if more > 0 {
		a.emit(dim + fmt.Sprintf("     … +%d lines (ctrl+o to expand)", more))
	}
}

var reHunk = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+(\d+)`)

// diffView formata um diff unificado com números de linha e fundo colorido.
func diffView(d string, w int) (add, del int, rows []string) {
	o, n := 0, 0
	for i, l := range strings.Split(strings.TrimRight(d, "\n"), "\n") {
		if i < 2 || l == "" {
			continue
		}
		num, bg := n, ""
		switch l[0] {
		case '@':
			if m := reHunk.FindStringSubmatch(l); m != nil {
				fmt.Sscan(m[1], &o)
				fmt.Sscan(m[2], &n)
			}
			if len(rows) > 0 {
				rows = append(rows, dim+"         …"+reset)
			}
			continue
		case '+':
			bg = bgAdd
			add++
			n++
		case '-':
			num, bg = o, bgDel
			del++
			o++
		case ' ':
			o++
			n++
		default: // "\ No newline at end of file"
			continue
		}
		mark := fmt.Sprintf("%5d %c ", num, l[0])
		for _, part := range wrap(clean(l[1:]), w-14) {
			t := mark + strings.TrimSuffix(part, reset)
			rows = append(rows, "     "+bg+t+strings.Repeat(" ", max(w-5-width(t), 0))+reset)
			mark = strings.Repeat(" ", 8)
		}
	}
	return add, del, rows
}

// ---------- resposta do modelo (markdown) ----------

var (
	reFence = regexp.MustCompile("^\\s*(```|~~~)")
	reHead  = regexp.MustCompile(`^#{1,6}\s+(.*)`)
	reItem  = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+`)
	reBold  = regexp.MustCompile(`\*\*(\S(?:.*?\S)?)\*\*`)
	reCode  = regexp.MustCompile("`([^`]+)`")
	reSep   = regexp.MustCompile(`^[\s|:-]+$`)
)

func inline(s string) string {
	s = reBold.ReplaceAllString(s, "\x1b[1m$1\x1b[22m")
	return reCode.ReplaceAllString(s, blue+"$1\x1b[39m")
}

func (a *app) text(t string) {
	a.partial += clean(t)
	for {
		l, rest, ok := strings.Cut(a.partial, "\n")
		if !ok {
			break
		}
		a.partial = rest
		a.mdLine(l)
	}
	w, h := size()
	a.pend = ""
	if a.md.mermaid {
		a.pend = "\n" + dim + fmt.Sprintf("  ◇ Diagram · %d lines", len(a.md.src)) + reset
	} else if pre := strings.Join(append(slices.Clone(a.md.table), a.partial), "\n"); strings.TrimSpace(pre) != "" {
		ls := wrap(inline(pre), w-2)
		ls = ls[max(0, len(ls)-h/2):]
		mark := "  "
		if !a.md.on {
			mark = "\n● "
		}
		a.pend = mark + strings.Join(ls, "\n  ")
	}
	a.draw()
}

func (a *app) textEnd() {
	l := a.partial
	a.partial, a.pend = "", ""
	if l != "" {
		a.mdLine(l)
	}
	a.mdTable()
	for _, l := range a.md.src { // diagrama que ficou pela metade
		a.mdPut("  "+blue+l, "  ")
	}
	a.md.src, a.md.mermaid = nil, false
	a.md.on, a.md.code, a.md.blank = false, false, false
}

// mdPut grava um parágrafo da resposta: o primeiro leva o ●.
func (a *app) mdPut(s, hang string) {
	first := "  "
	if !a.md.on {
		a.pend = ""
		a.emit("")
		first = "● "
	}
	a.md.on, a.md.blank = true, false
	a.block(first, "  "+hang, s)
}

func (a *app) mdLine(l string) {
	a.pend = ""
	if reFence.MatchString(l) {
		a.mdTable()
		if a.md.code = !a.md.code; a.md.code {
			a.md.mermaid = strings.Contains(l, "mermaid")
		} else if a.md.mermaid {
			src := strings.Join(a.md.src, "\n")
			a.md.src, a.md.mermaid = nil, false
			a.diagram(src)
		}
		return
	}
	if a.md.mermaid {
		a.md.src = append(a.md.src, l)
		return
	}
	if a.md.code {
		a.mdPut("  "+blue+l, "  ")
		return
	}
	t := strings.TrimSpace(l)
	if strings.HasPrefix(t, "|") {
		a.md.table = append(a.md.table, t)
		return
	}
	a.mdTable()
	switch {
	case t == "":
		if a.md.on && !a.md.blank {
			a.emit("")
			a.md.blank = true
		}
	case reHead.MatchString(t):
		a.mdPut(bold+inline(reHead.FindStringSubmatch(t)[1]), "")
	case strings.HasPrefix(t, ">"):
		a.mdPut(dim+"▎ "+inline(strings.TrimSpace(t[1:])), "  ")
	case reItem.MatchString(l):
		a.mdPut(inline(l), strings.Repeat(" ", len(reItem.FindString(l))))
	default:
		a.mdPut(inline(l), "")
	}
}

// mdTable desenha a tabela acumulada; se não couber na tela, vai como texto.
func (a *app) mdTable() {
	if len(a.md.table) == 0 {
		return
	}
	var rows [][]string
	var cols []int
	for _, l := range a.md.table {
		if reSep.MatchString(l) {
			continue
		}
		cells := strings.Split(strings.Trim(l, "|"), "|")
		for i := range cells {
			cells[i] = inline(strings.TrimSpace(cells[i]))
			if i == len(cols) {
				cols = append(cols, 0)
			}
			cols[i] = max(cols[i], width(cells[i]))
		}
		rows = append(rows, cells)
	}
	raw := a.md.table
	a.md.table = nil
	w, _ := size()
	total := 1
	for _, c := range cols {
		total += c + 3
	}
	if total > w-2 {
		for _, l := range raw {
			a.mdPut(inline(l), "")
		}
		return
	}
	line := func(l, m, r string) {
		var ps []string
		for _, c := range cols {
			ps = append(ps, strings.Repeat("─", c+2))
		}
		a.mdPut(faint+l+strings.Join(ps, m)+r, "")
	}
	line("┌", "┬", "┐")
	for i, cells := range rows {
		s := faint + "│" + reset
		for j, c := range cols {
			v := ""
			if j < len(cells) {
				v = cells[j]
			}
			s += " " + v + reset + strings.Repeat(" ", c-width(v)) + faint + " │" + reset
		}
		a.mdPut(s, "")
		if i == 0 && len(rows) > 1 {
			line("├", "┼", "┤")
		}
	}
	line("└", "┴", "┘")
}

// ---------- entrada ----------

// suggest devolve os índices de commands que combinam com o que foi digitado.
func (a *app) suggest() (out []int) {
	s := string(a.buf)
	if a.label != "" || !strings.HasPrefix(s, "/") {
		return nil
	}
	for i, c := range commands {
		if strings.HasPrefix(c.name, s) {
			out = append(out, i)
		}
	}
	a.sug = min(a.sug, max(len(out)-1, 0))
	return out
}

func (a *app) setBuf(s string) { a.buf, a.pos = []rune(s), utf8.RuneCountInString(s) }

// edit aplica uma tecla à caixa de entrada. Devolve "submit", "empty", "stop", "quit" ou "".
func (a *app) edit(k key) string {
	a.keyAt = time.Now()
	sug := a.suggest()
	helpWas := a.help
	a.help = false
	switch k.name {
	case "text":
		if k.text == "?" && len(a.buf) == 0 && a.label == "" {
			a.help = !helpWas
			return ""
		}
		a.buf = slices.Insert(a.buf, a.pos, []rune(k.text)...)
		a.pos += utf8.RuneCountInString(k.text)
	case "enter":
		if len(sug) > 0 {
			a.setBuf(commands[sug[a.sug]].name)
		}
		if strings.TrimSpace(string(a.buf)) == "" {
			return "empty"
		}
		return "submit"
	case "tab":
		if len(sug) > 0 {
			a.setBuf(commands[sug[a.sug]].name + " ")
		}
	case "back":
		if a.pos > 0 {
			a.buf, a.pos = slices.Delete(a.buf, a.pos-1, a.pos), a.pos-1
		}
	case "del":
		if a.pos < len(a.buf) {
			a.buf = slices.Delete(a.buf, a.pos, a.pos+1)
		}
	case "ctrl-w":
		i := a.pos
		for i > 0 && unicode.IsSpace(a.buf[i-1]) {
			i--
		}
		for i > 0 && !unicode.IsSpace(a.buf[i-1]) {
			i--
		}
		a.buf, a.pos = slices.Delete(a.buf, i, a.pos), i
	case "ctrl-u":
		a.setBuf("")
	case "left":
		a.pos = max(a.pos-1, 0)
	case "right":
		a.pos = min(a.pos+1, len(a.buf))
	case "home":
		a.pos = 0
	case "end":
		a.pos = len(a.buf)
	case "up", "down":
		d := 1
		if k.name == "up" {
			d = -1
		}
		if len(sug) > 0 {
			a.sug = (a.sug + d + len(sug)) % len(sug)
		} else if i := a.hi + d; a.label == "" && i >= 0 && i <= len(a.hist) {
			a.hi = i
			a.setBuf(append(slices.Clone(a.hist), "")[i])
		}
	case "shift-tab":
		a.mode = (a.mode + 1) % 3
	case "ctrl-o":
		if a.last != "" {
			a.emit("")
			a.block("  ", "  ", dim+clean(a.last))
		}
	case "ctrl-l":
		if a.tty {
			os.Stdout.WriteString("\x1b[2J\x1b[H")
			a.drawn, a.shown = nil, ""
		}
	case "esc":
		if len(a.buf) == 0 && !helpWas {
			return "stop"
		}
		a.setBuf("")
	case "ctrl-c":
		if len(a.buf) == 0 && time.Since(a.quitAt) < 2*time.Second {
			return "quit"
		}
		a.quitAt = time.Now()
		a.setBuf("")
	case "eof":
		if len(a.buf) == 0 {
			return "quit"
		}
		a.setBuf("")
	}
	return ""
}

// take esvazia a caixa de entrada e devolve o texto.
func (a *app) take() string {
	s := strings.TrimSpace(string(a.buf))
	a.setBuf("")
	a.hist = append(a.hist, s)
	a.hi = len(a.hist)
	return s
}

// input espera a próxima mensagem; false = sair.
func (a *app) input() (string, bool) {
	for {
		a.draw()
		select {
		case <-a.winch:
		case k := <-a.keys:
			switch a.edit(k) {
			case "submit":
				return a.take(), true
			case "quit":
				return "", false
			}
		}
	}
}

// prompt faz uma pergunta de texto livre; Enter vazio ou Esc devolvem "".
func (a *app) prompt(label string) string {
	old, pos := a.buf, a.pos
	a.setBuf("")
	a.label = label
	defer func() { a.label, a.buf, a.pos = "", old, pos }()
	for {
		a.draw()
		select {
		case <-a.winch:
		case k := <-a.keys:
			switch a.edit(k) {
			case "submit":
				return strings.TrimSpace(string(a.buf))
			case "empty", "stop", "quit":
				return ""
			}
		}
	}
}

// busyKey trata teclas enquanto o modelo ou um comando roda; true = parar.
func (a *app) busyKey(k key) bool {
	if stops(k) {
		return true
	}
	if a.edit(k) == "submit" {
		a.queue = append(a.queue, a.take())
	}
	a.draw()
	return false
}

// wait roda f com o spinner na tela; Esc chama stop e devolve true.
func (a *app) wait(label string, stop func(), f func()) (aborted bool) {
	old := a.busy
	a.busy = label
	defer func() { a.busy = old }()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	tick := time.NewTicker(120 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return aborted
		case <-tick.C:
			a.draw()
		case k := <-a.keys:
			if a.busyKey(k) {
				aborted = true
				stop()
			}
		}
	}
}

// choose mostra um menu e devolve o índice escolhido, ou -1 no Esc.
func (a *app) choose(d dialog) int {
	// Quem estava digitando não pode aprovar sem querer: o menu só aceita tecla depois de uma pausa.
	for pause := 300 * time.Millisecond; ; {
		if time.Since(a.keyAt) < time.Second {
			pause = 900 * time.Millisecond
		}
		a.draw()
		select {
		case k := <-a.keys:
			if a.busyKey(k) {
				return -1
			}
			continue
		case <-time.After(pause):
		}
		break
	}
	if _, h := size(); strings.Count(d.body, "\n")+width(d.body)/60 > h/3 { // alto demais para a área viva
		a.emit("")
		a.block("   ", "   ", clean(d.body))
		d.body = "(full text above)"
	}
	a.dlg = &d
	defer func() { a.dlg = nil; a.draw() }()
	for {
		a.draw()
		select {
		case <-a.winch:
		case k := <-a.keys:
			switch n := len(d.opts); {
			case k.name == "up":
				d.sel = (d.sel + n - 1) % n
			case k.name == "down":
				d.sel = (d.sel + 1) % n
			case k.name == "enter":
				return d.sel
			case stops(k):
				return -1
			case len(k.text) == 1 && k.text[0] >= '1' && int(k.text[0]-'0') <= n:
				return int(k.text[0] - '1')
			}
		}
	}
}
