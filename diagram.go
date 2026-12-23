// Diagramas: um bloco ```mermaid na resposta vira imagem (Chromium sem janela) e aparece dentro do kitty.
package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

//go:embed mermaid.min.js
var mermaidJS []byte // mermaid 12.4.1, do registro do npm

// O CSP barra a rede: o texto do diagrama vem do modelo e não pode carregar nada de fora.
const mermaidHTML = `<!doctype html><meta charset=utf-8>
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'unsafe-inline' file:; style-src 'unsafe-inline'; img-src data:">
<style>html,body{margin:0;background:transparent}#c{display:inline-block;background:#16181a;border-radius:14px;padding:24px}
svg{display:block;max-width:1340px;max-height:2300px}</style>
<div id=c></div><script src="mermaid.min.js"></script><script>
const w={useMaxWidth:false};
mermaid.initialize({startOnLoad:false,securityLevel:'strict',theme:'base',fontFamily:'Noto Sans, sans-serif',
flowchart:w,sequence:w,er:w,state:w,class:w,mindmap:w,gantt:w,journey:w,timeline:w,pie:w,themeVariables:{darkMode:true,
background:'#16181a',fontSize:'16px',primaryColor:'#1d2b22',primaryBorderColor:'#50c878',primaryTextColor:'#e8ece9',
secondaryColor:'#22302f',tertiaryColor:'#1b2320',lineColor:'#a0e6b4',textColor:'#e8ece9',edgeLabelBackground:'#16181a',
clusterBkg:'#1a1f1c',clusterBorder:'#3f6b50',noteBkgColor:'#2a352e',noteTextColor:'#e8ece9',noteBorderColor:'#3f6b50',
useGradient:false,dropShadow:'none'}});
mermaid.render('d',SRC).then(r=>{c.innerHTML=r.svg;console.log('MERMAID_OK')})
.catch(e=>console.log('MERMAID_ERR '+JSON.stringify(String(e.message||e))));
</script>`

// badDiagram: o Mermaid recusou; o modelo pode corrigir.
type badDiagram struct{ error }

var reMermaid = regexp.MustCompile(`MERMAID_(?:(OK)|ERR (".*")", source:)`)

// renderMermaid devolve o caminho do PNG; o mesmo diagrama não é desenhado duas vezes.
func renderMermaid(ctx context.Context, dir, src string) (string, error) {
	out := filepath.Join(dir, fmt.Sprintf("%x.png", sha256.Sum256([]byte(mermaidHTML+src)))[:16]+".png")
	if exists(out) {
		return out, nil
	}
	browser := ""
	for _, b := range []string{"chromium", "google-chrome-stable"} {
		if p, err := exec.LookPath(b); err == nil {
			browser = p
			break
		}
	}
	if browser == "" {
		return "", errors.New("chromium not found")
	}
	tmp, err := os.MkdirTemp("", "harness-mermaid-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	js, _ := json.Marshal(src) // o Marshal já escapa < e >, então não dá para fechar o <script>
	page, shot := filepath.Join(tmp, "p.html"), filepath.Join(tmp, "p.png")
	if err := errors.Join(
		os.WriteFile(filepath.Join(tmp, "mermaid.min.js"), mermaidJS, 0o600),
		os.WriteFile(page, []byte(strings.Replace(mermaidHTML, "SRC", string(js), 1)), 0o600),
		os.MkdirAll(dir, 0o700)); err != nil {
		return "", err
	}
	var log capped
	c := exec.CommandContext(ctx, browser, "--headless", "--disable-gpu", "--user-data-dir="+filepath.Join(tmp, "u"), "--no-first-run",
		"--hide-scrollbars", "--force-device-scale-factor=2", "--window-size=1400,2400", "--default-background-color=00000000",
		"--virtual-time-budget=15000", "--enable-logging=stderr", "--screenshot="+shot, "file://"+page)
	c.Stderr = &log
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	c.WaitDelay = 2 * time.Second
	err = c.Run()
	m := reMermaid.FindSubmatch(log.b)
	switch {
	case m == nil:
		return "", fmt.Errorf("chromium did not draw it (%v)", err)
	case m[1] == nil:
		var s string
		if json.Unmarshal(m[2], &s) != nil {
			s = string(m[2])
		}
		return "", badDiagram{errors.New(s)}
	}
	return out, crop(shot, out)
}

// crop corta a sobra transparente da captura.
func crop(from, to string) error {
	f, err := os.Open(from)
	if err != nil {
		return err
	}
	defer f.Close()
	src, err := png.Decode(f)
	if err != nil {
		return err
	}
	box := image.Rectangle{}
	for y := src.Bounds().Min.Y; y < src.Bounds().Max.Y; y++ {
		for x := src.Bounds().Min.X; x < src.Bounds().Max.X; x++ {
			if _, _, _, alpha := src.At(x, y).RGBA(); alpha != 0 {
				box = box.Union(image.Rect(x, y, x+1, y+1))
			}
		}
	}
	if box.Empty() {
		return errors.New("empty image")
	}
	dst := image.NewNRGBA(image.Rect(0, 0, box.Dx(), box.Dy()))
	draw.Draw(dst, dst.Bounds(), src, box.Min, draw.Src)
	w, err := os.Create(to + ".tmp")
	if err != nil {
		return err
	}
	if err := errors.Join(png.Encode(w, dst), w.Close()); err != nil {
		return err
	}
	return os.Rename(to+".tmp", to)
}

// imageCells calcula quantas colunas e linhas a imagem (capturada em 2x) ocupa, sem passar da tela.
func imageCells(iw, ih, cw, ch, w, h int) (cols, rows int) {
	cols = max(min(iw/2/cw, w-4), 1)
	rows = max((cols*cw*ih/iw+ch-1)/ch, 1)
	if limit := max(h-6, 3); rows > limit {
		rows = limit
		cols = max(rows*ch*iw/ih/cw, 1)
	}
	return cols, rows
}

// image desenha o PNG no histórico pelo protocolo gráfico do kitty; false = este terminal não mostra imagem.
func (a *app) image(path string) bool {
	if !a.tty || os.Getenv("KITTY_WINDOW_ID") == "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	cfg, err := png.DecodeConfig(f)
	if err != nil {
		return false
	}
	var ws struct{ row, col, x, y uint16 }
	ioctl(1, syscall.TIOCGWINSZ, unsafe.Pointer(&ws))
	cw, ch := 10, 20
	if ws.x > 0 && ws.col > 0 && ws.y > 0 && ws.row > 0 {
		cw, ch = max(int(ws.x/ws.col), 1), max(int(ws.y/ws.row), 1)
	}
	w, h := size()
	cols, rows := imageCells(cfg.Width, cfg.Height, cw, ch, w, h)
	// abre espaço rolando a tela, volta, desenha sem mover o cursor (C=1) e desce; q=2 evita resposta no teclado
	a.emit(strings.Repeat("\n", rows) + fmt.Sprintf("\x1b[%dA\r\x1b[2C\x1b_Ga=T,f=100,t=f,q=2,C=1,c=%d,r=%d;%s\x1b\\\x1b[%dB\r", rows, cols, rows,
		base64.StdEncoding.EncodeToString([]byte(path)), rows) + a.fileLink(path))
	return true
}

// fileLink é um caminho clicável (ctrl+shift+clique no kitty).
func (a *app) fileLink(path string) string {
	show := path
	if under(path, a.home) {
		show = "~" + path[len(a.home):]
	}
	return dim + "  \x1b]8;;file://" + path + "\x1b\\" + show + "\x1b]8;;\x1b\\" + reset
}

// diagram mostra um bloco mermaid da resposta; se ele vier errado, guarda o erro para o modelo corrigir.
func (a *app) diagram(src string) {
	if !a.md.on {
		a.mdPut("Diagram:", "")
	}
	if !a.md.blank {
		a.emit("")
	}
	a.md.blank = false
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	var path string
	var err error
	if a.wait("Drawing the diagram", cancel, func() { path, err = renderMermaid(ctx, filepath.Join(a.state, "diagrams"), src) }) {
		a.keys <- key{name: "esc"} // o Esc era para parar tudo, não só o desenho
		return
	}
	if err == nil && a.image(path) {
		return
	}
	for l := range strings.Lines(src) {
		a.mdPut("  "+blue+strings.TrimSuffix(l, "\n"), "  ")
	}
	if err == nil {
		a.emit(a.fileLink(path))
		return
	}
	first, _, _ := strings.Cut(err.Error(), "\n")
	a.say(red, "✗ Could not draw the diagram: %s", first)
	if errors.As(err, new(badDiagram)) {
		a.diagErr = err.Error()
	}
}
