package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testApp(t *testing.T) *app {
	a := newApp(t.TempDir())
	a.state = t.TempDir()
	a.model, a.mode = "teste", modeAuto
	return a
}

func put(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSandbox(t *testing.T) {
	a := testApp(t)
	fake := filepath.Join(a.home, ".cache", fmt.Sprintf("harness-teste-%d", os.Getpid())) // segredo de mentira
	os.MkdirAll(fake, 0o700)
	defer os.RemoveAll(fake)
	put(t, filepath.Join(fake, "chave"), "SEGREDO")
	a.secrets = append(a.secrets, fake)
	// mesmo tipo de socket que o kitty abre
	l, err := net.Listen("unix", "@harness-teste")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	t.Setenv("MINHA_API_KEY", "SEGREDO")
	connect := `python3 -I -c 'import socket; socket.socket(socket.AF_UNIX).connect("\0harness-teste"); print("CONECTOU")'`

	if out, _, _ := a.bash("exit 0", false, time.Minute); out != "" {
		t.Fatalf("sandbox nem subiu: %s", out)
	}
	for _, c := range []struct {
		mode     int
		cmd      string
		ok       bool
		contains string
	}{
		{modeAuto, "echo oi > a.txt && cat a.txt", true, "oi"},
		{modeAuto, "touch ~/harness-proibido", false, "Read-only"},
		{modeAuto, "cat " + fake + "/chave", false, ""},
		{modeAuto, "echo [$MINHA_API_KEY]", true, "[]"},
		{modeAuto, "ls /run/docker.sock /run/user", false, ""},
		{modeAuto, connect, false, "PermissionError"},
		{modeAuto, "getent hosts go.dev", true, ""},
		{modeAuto, "sleep 30 & echo fim", true, "fim"},
		{modePlan, "cat a.txt", true, "oi"},
		{modePlan, "echo x > b.txt", false, "Read-only"},
		{modePlan, "curl -sm3 " + base, false, ""},
	} {
		a.mode = c.mode
		start := time.Now()
		out, code, _ := a.bash(c.cmd, false, time.Minute)
		if (code == 0) != c.ok || !strings.Contains(out, c.contains) || strings.Contains(out, "SEGREDO") || time.Since(start) > 10*time.Second {
			t.Errorf("%s %q: exit %d, saída %q", modeNames[c.mode], c.cmd, code, out)
		}
	}
	a.mode = modePlan
	if _, code, _ := a.bash("id", true, time.Minute); code != -1 {
		t.Error("plan deixou sair do sandbox")
	}
	if r, _ := a.save("Write", "x.go", "x"); !strings.HasPrefix(r, "denied") || exists(filepath.Join(a.cwd, "x.go")) {
		t.Error("plan gravou arquivo")
	}
}

func TestHomeNaoEProjeto(t *testing.T) {
	a := testApp(t)
	a.cwd = a.home
	if out, code, _ := a.bash("touch harness-proibido", false, time.Minute); code == 0 {
		t.Error("auto na home gravou:", out)
	}
	if _, in := a.resolve("x.go"); in {
		t.Error("arquivo na home contou como projeto: auto editaria sem perguntar")
	}
}

func TestResolve(t *testing.T) {
	a := testApp(t)
	out := t.TempDir()
	os.Symlink(out, filepath.Join(a.cwd, "link"))
	os.Symlink(filepath.Join(out, "nada"), filepath.Join(a.cwd, "quebrado"))
	for p, want := range map[string]bool{"a/b.go": true, "../x": false, "link/x": false, "quebrado": false, "/etc/passwd": false, "~/.ssh/id": false} {
		if r, in := a.resolve(p); in != want {
			t.Errorf("%s → %s dentro=%v", p, r, in)
		}
	}
	if r, _ := a.resolve("~/.ssh/id"); !a.secret(r) {
		t.Error("~/.ssh não é sensível:", r)
	}
}

func TestAsk(t *testing.T) {
	a := testApp(t)
	a.mode = modeAsk
	answer := func(s string) {
		go func() {
			time.Sleep(1300 * time.Millisecond) // depois da pausa de segurança do menu
			ks, _ := parseKeys([]byte(s))
			for _, k := range ks {
				a.keys <- k
			}
		}()
	}
	a.keys <- key{"text", "1"} // digitado antes da pergunta: não pode aprovar
	answer("4nao quero\r")
	if out, code, _ := a.bash("touch x", false, time.Minute); code != -1 || !strings.Contains(out, "nao quero") || exists(filepath.Join(a.cwd, "x")) {
		t.Error("negar:", out, code)
	}
	answer("2")
	a.bash("touch x", false, time.Minute)
	if _, code, _ := a.bash("touch x y", false, time.Minute); code != 0 || !exists(filepath.Join(a.cwd, "y")) {
		t.Error("sempre não valeu para touch x")
	}
	answer("\x1b")
	if _, _, abort := a.bash("touch z", false, time.Minute); !abort {
		t.Error("Esc não parou")
	}
	for cmd, want := range map[string]string{"go test ./...": "go test", "rm -rf x": "rm -rf x", "go test; rm x": "go test; rm x", "go test $(x)": "go test $(x)", "go test\nrm x": "go test\nrm x"} {
		if k := allowKey(cmd); k != want {
			t.Errorf("allowKey(%q) = %q", cmd, k)
		}
	}
}

func TestKeys(t *testing.T) {
	var ks []key
	var buf []byte
	for _, b := range []byte("é\x1b[A\x1b[Z\x1b[200~a\rb\x1b[201~\r") { // um byte por vez, menos ESC solto
		buf = append(buf, b)
		if len(buf) == 1 && b == 0x1b {
			continue
		}
		var k []key
		k, buf = parseKeys(buf)
		ks = append(ks, k...)
	}
	if got := fmt.Sprint(ks); got != "[{text é} {up } {shift-tab } {text a\nb} {enter }]" {
		t.Error(got)
	}
	if s := clean("a\x1b]0;x\x07\rb‮"); strings.ContainsAny(s, "\x1b\x07\r‮") {
		t.Errorf("%q", s)
	}
}

func TestSmall(t *testing.T) {
	if got := htmlText("<head><title>x</title></head><p>a &amp; b</p><script>mal()</script><p>c</p>"); got != "a & b\nc" {
		t.Errorf("%q", got)
	}
	if r := webFetch(t.Context(), "http://127.0.0.1:9931/health", 0); !strings.Contains(r, "local address") {
		t.Error(r)
	}
	a := testApp(t)
	if s := a.clip(strings.Repeat("é", 20000)); len(s) > maxOut+300 {
		t.Error(len(s))
	}
	put(t, filepath.Join(a.cwd, "f"), "a\nb\nc\n")
	if s := readFile(filepath.Join(a.cwd, "f"), 2, 1); s != "b\n[… continues: use offset=3]" {
		t.Errorf("%q", s)
	}
	if s := a.checkCmd([]string{"./x y.py", "./s.sh"}); s != "bash -n './s.sh' && python3 -m py_compile './x y.py'" {
		t.Error(s)
	}
}

// Um turno inteiro: o servidor cai no meio, o modelo entrega código quebrado, o teste obrigatório pega e ele corrige.
func TestTurn(t *testing.T) {
	a := testApp(t)
	put(t, filepath.Join(a.cwd, "go.mod"), "module x\n\ngo 1.27\n")
	retryWait = func(int) time.Duration { return 0 }
	n := 0
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		n++
		text := func(s string) {
			j, _ := json.Marshal(s)
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", j)
		}
		write := func(src string) {
			args, _ := json.Marshal(map[string]string{"path": "x.go", "content": src})
			for i, part := range []string{string(args[:7]), string(args[7:])} { // argumentos chegam picados
				j, _ := json.Marshal(part)
				name := map[int]string{0: `"id":"c","function":{"name":"write",`, 1: `"function":{`}[i]
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,%s\"arguments\":%s}}]}}]}\n\n", name, j)
			}
		}
		switch n {
		case 1:
			text("vou fa") // cai sem [DONE]
			return
		case 2:
			fmt.Fprint(w, `data: {"error":{"code":500,"message":"ErrorDeviceLost"}}`+"\n\n")
			return
		case 3:
			write("package x\n\nfunc F() int { return \"a\" }\n")
		case 5:
			write("package x\n\nfunc F() int { return 1 }\n")
		default:
			text("pronto")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	old := base
	base = srv.URL
	defer func() { base = old }()

	a.turn("faça x.go")
	var roles []string
	for _, m := range a.msgs {
		roles = append(roles, m.Role)
	}
	if got := strings.Join(roles, " "); n != 6 || got != "user assistant tool assistant user assistant tool assistant" {
		t.Fatalf("%d chamadas, histórico: %s", n, got)
	}
	if f := a.msgs[4].Content; !strings.Contains(f, "[harness]") || !strings.Contains(f, "x.go:3") {
		t.Error("o erro do compilador não chegou ao modelo:", f)
	}

	// retomar a sessão do disco dá o mesmo histórico
	b := testApp(t)
	b.cwd, b.state = a.cwd, a.state
	if err := b.resume(""); err != nil || len(b.msgs) != len(a.msgs) {
		t.Error(err, len(b.msgs))
	}
	// sessão morta no meio de uma chamada volta válida
	b.add(msg{Role: "assistant", ToolCalls: []call{{ID: "1"}, {ID: "2"}}})
	b.add(msg{Role: "tool", ToolCallID: "1"})
	c := testApp(t)
	c.cwd, c.state = a.cwd, a.state
	c.resume("")
	if k := len(c.msgs); c.msgs[k-2].ToolCallID != "2" || c.msgs[k-1].Role != "assistant" {
		t.Error("sessão interrompida voltou quebrada")
	}
}

func TestMermaid(t *testing.T) {
	a := testApp(t)
	p, err := renderMermaid(t.Context(), a.state, "flowchart LR\n  A[\"</script> é\"] --> B")
	if err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(p)
	if c, err := png.DecodeConfig(f); err != nil || c.Width < 200 || c.Width > 1200 || c.Height < 100 {
		t.Error("imagem estranha:", c, err)
	}
	if _, err := renderMermaid(t.Context(), a.state, "flowchart LR\n  A[API (v2)] --> B"); !errors.As(err, new(badDiagram)) || !strings.Contains(err.Error(), "line 2") {
		t.Error("erro de sintaxe não voltou:", err)
	}
	for _, c := range [][6]int{{2784, 739, 10, 21, 120, 45}, {1060, 1134, 10, 21, 120, 45}, {400, 4600, 10, 21, 60, 30}, {8000, 100, 10, 21, 60, 10}} {
		if cols, rows := imageCells(c[0], c[1], c[2], c[3], c[4], c[5]); cols < 1 || cols > c[4] || rows < 1 || rows > c[5]-5 {
			t.Error(c, cols, rows)
		}
	}

	// o modelo erra o diagrama, recebe o erro e corrige; texto depois do bloco não se perde
	n := 0
	var last string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		last = string(b)
		n++
		src := "Veja:\n```mermaid\nflowchart LR\n  A[x (y)] --> B\n```\nfim"
		if n > 1 {
			src = "```mermaid\nflowchart LR\n  A --> B\n```\n"
		}
		j, _ := json.Marshal(src)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\ndata: [DONE]\n\n", j)
	}))
	defer srv.Close()
	old := base
	base = srv.URL
	defer func() { base = old }()
	if !a.turn("desenha") || n != 2 || !strings.Contains(last, "erro de sintaxe") || a.diagErr != "" || a.md.mermaid {
		t.Errorf("%d chamadas, diagErr %q", n, a.diagErr)
	}
}

func TestThinkBudget(t *testing.T) {
	a := testApp(t)
	for lvl, want := range map[string]any{"off": nil, "low": 2048.0, "high": 16384.0, "xhigh": nil} {
		a.think = lvl
		var m map[string]any
		json.Unmarshal(a.body(), &m)
		if m["thinking_budget_tokens"] != want {
			t.Errorf("%s: %v", lvl, m["thinking_budget_tokens"])
		}
	}
}

// fakeModel responde cada chamada com o próximo texto; "400" vira erro HTTP.
func fakeModel(t *testing.T, replies ...string) *[]string {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s := replies[min(len(bodies), len(replies)-1)]
		bodies = append(bodies, string(b))
		if s == "400" {
			http.Error(w, "context", 400)
			return
		}
		if args, ok := strings.CutPrefix(s, "TOOL"); ok { // chama write com esses argumentos
			j, _ := json.Marshal(args)
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c\",\"function\":{\"name\":\"write\",\"arguments\":%s}}]}}]}\n\ndata: [DONE]\n\n", j)
			return
		}
		j, _ := json.Marshal(s)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\ndata: [DONE]\n\n", j)
	}))
	old := base
	base = srv.URL
	t.Cleanup(func() { base = old; srv.Close() })
	return &bodies
}

func TestCompact(t *testing.T) {
	a := testApp(t)
	big := strings.Repeat("x", 5000)
	a.add(msg{Role: "user", Content: "oi"})
	a.add(msg{Role: "assistant", ToolCalls: []call{{ID: "1"}}})
	a.add(msg{Role: "tool", ToolCallID: "1", Content: big})
	a.add(msg{Role: "assistant", Content: "feito"})
	first := a.sess.Name()

	fakeModel(t, "400")
	a.compact()
	if len(a.msgs) != 4 || a.msgs[2].Content != big || a.sess.Name() != first {
		t.Fatal("falhou e mesmo assim mexeu na conversa")
	}
	fakeModel(t, "")
	a.compact()
	if len(a.msgs) != 4 {
		t.Fatal("aceitou resumo vazio")
	}
	bodies := fakeModel(t, "400", "o resumo")
	time.Sleep(2 * time.Millisecond) // o nome da sessão é a hora em ms
	a.compact()
	if len(a.msgs) != 2 || !strings.HasSuffix(a.msgs[0].Content, "o resumo") || a.sess.Name() == first {
		t.Fatalf("%+v", a.msgs)
	}
	if len(*bodies) != 2 || strings.Contains((*bodies)[1], big) {
		t.Error("a segunda tentativa não encurtou as saídas")
	}
	if b, _ := os.ReadFile(first); strings.Count(string(b), "\n") != 4 {
		t.Error("a sessão antiga mudou")
	}
}

func TestUndo(t *testing.T) {
	a := testApp(t)
	f, novo := filepath.Join(a.cwd, "a.txt"), filepath.Join(a.cwd, "d/novo.txt")
	put(t, f, "um")
	os.Chmod(f, 0o755)
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	pedido := func() { a.undos = append(a.undos, map[string]*edited{}) }
	pedido()
	a.save("write", "a.txt", "dois")
	pedido()
	a.save("write", "a.txt", "tres")
	a.save("write", "a.txt", "quatro")
	a.save("write", "d/novo.txt", "x")
	pedido() // pedido que não mudou nada
	a.undo()
	if read(f) != "dois" || exists(novo) || !strings.Contains(a.notice, "a.txt, d/novo.txt") {
		t.Fatal(read(f), exists(novo), a.notice)
	}
	put(t, f, "mexi depois")
	key := func(s string) {
		go func() { time.Sleep(1300 * time.Millisecond); a.keys <- key{"text", s} }()
	}
	key("1")
	a.undo()
	if read(f) != "mexi depois" {
		t.Fatal("sobrescreveu sem permissão")
	}
	key("2")
	a.undo()
	if i, _ := os.Stat(f); read(f) != "um" || i.Mode().Perm() != 0o755 {
		t.Fatal(read(f), i.Mode())
	}
	a.undo()
}

func TestSessions(t *testing.T) {
	a := testApp(t)
	a.add(msg{Role: "user", Content: "[modo plan: só leitura.]\nprimeira\nconversa"})
	a.add(msg{Role: "assistant", Content: "ok"})
	one := a.sess.Name()
	a.reset()
	time.Sleep(5 * time.Millisecond)
	a.add(msg{Role: "user", Content: summaryNote + "tudo certo"})
	two := a.sess.Name()
	a.reset()
	os.Chtimes(one, time.Time{}, time.Now().Add(-time.Hour))
	ss := a.sessions()
	if len(ss) != 2 || ss[0].path != two || ss[0].first != "(summary) tudo certo" || ss[1].first != "primeira conversa" {
		t.Fatalf("%+v", ss)
	}
	a.resume("")
	go func() { time.Sleep(1300 * time.Millisecond); a.keys <- key{"text", "1"} }()
	a.pickSession() // a aberta não aparece na lista
	if a.sess.Name() != one || len(a.msgs) != 2 {
		t.Fatal(a.sess.Name(), len(a.msgs))
	}
	if ss := a.sessions(); ss[0].path != one { // reaberta vira a última usada
		t.Error("-c não abriria a última usada")
	}
}
