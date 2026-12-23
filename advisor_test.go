package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// CLIs falsos: guardam os argumentos e a pergunta, e respondem.
func fakeCLIs(t *testing.T, a *app) (seen func() string) {
	d := t.TempDir()
	log := d + "/log"
	claude := "#!/bin/sh\necho \"claude $@\" >> " + log + "\ncat >> " + log + "\n[ -e " + d + "/fail ] && { echo sem login; exit 1; }\necho conselho-claude\n"
	codex := `#!/bin/sh
[ "$1" = debug ] && { echo '{"models":[{"slug":"gpt-x","visibility":"list"},{"slug":"oculto","visibility":"hide"}]}'; exit; }
echo "codex $@" >> ` + log + `
cat >> ` + log + `
echo "segredo:$(cat ` + a.home + `/segredo/chave 2>/dev/null)" >> ` + log + `
while [ "$1" != -o ]; do shift; done
echo conselho-codex > "$2"
`
	for n, s := range map[string]string{"claude": claude, "codex": codex} {
		put(t, d+"/"+n, s)
		os.Chmod(d+"/"+n, 0o755)
	}
	t.Setenv("PATH", d+":"+os.Getenv("PATH"))
	return func() string { b, _ := os.ReadFile(log); os.Remove(log); return string(b) }
}

func TestAdvisor(t *testing.T) {
	a := testApp(t)
	a.home = t.TempDir()
	os.Mkdir(a.home+"/segredo", 0o700)
	put(t, a.home+"/segredo/chave", "xyz")
	a.secrets = []string{a.home + "/segredo"}
	seen := fakeCLIs(t, a)

	if strings.Contains(string(a.tools()), "advisor") {
		t.Error("ferramenta visível sem conselheiro escolhido")
	}
	if ms := codexModels(); len(ms) != 1 || ms[0] != "gpt-x" {
		t.Error("modelos do codex:", ms)
	}
	a.add(msg{Role: "user", Content: "conserte o parser"})
	a.add(msg{Role: "assistant", Content: "não consigo"})

	// escolhe pelo nome e o nível no menu; a escolha vale na próxima abertura
	go func() { time.Sleep(1300 * time.Millisecond); a.keys <- key{"text", "1"} }()
	a.advisorCommand("opus")
	b := testApp(t)
	b.state = a.state
	b.loadAdvisor()
	if b.adv != (advisor{"claude", "opus", "low"}) || !strings.Contains(string(b.body()), `"name":"advisor"`) {
		t.Fatalf("%+v", b.adv)
	}

	a.advisorCommand("por que falha?")
	got := seen()
	for _, w := range []string{"--model opus --effort low --restricted", "--tools Read,Grep,Glob", "conserte o parser", "# Pergunta\npor que falha?"} {
		if !strings.Contains(got, w) {
			t.Errorf("faltou %q em:\n%s", w, got)
		}
	}
	if n := len(a.msgs); n != 4 || !strings.Contains(a.msgs[2].Content, "conselho-claude") {
		t.Fatalf("%+v", a.msgs)
	}

	a.adv = advisor{"codex", "gpt-x", "max"}
	var c call
	c.Function.Name, c.Function.Arguments = "advisor", `{"question":"e agora?"}`
	a.msgs = append(a.msgs, msg{Role: "assistant", ToolCalls: []call{c}})
	r, _ := a.tool(c)
	got = seen()
	if r != "conselho-codex" || !strings.Contains(got, "-s read-only") || !strings.Contains(got, "e agora?") {
		t.Errorf("%q\n%s", r, got)
	}
	if strings.Contains(got, "[ferramenta advisor]") {
		t.Error("mandou a própria consulta na conversa")
	}
	if strings.Contains(got, "segredo:xyz") {
		t.Error("o codex enxergou uma pasta sensível")
	}
	for range maxAsks {
		r, _ = a.tool(c)
	}
	if !strings.Contains(r, "limit") {
		t.Error("não limitou as consultas:", r)
	}

	// falha não entra na conversa
	a.adv = advisor{"claude", "opus", "low"}
	p := strings.Split(os.Getenv("PATH"), ":")[0]
	put(t, filepath.Join(p, "fail"), "")
	n := len(a.msgs)
	if _, _, err := a.consult("x"); err == nil || !strings.Contains(err.Error(), "sem login") {
		t.Error(err)
	}
	a.askAdvisor("x")
	if len(a.msgs) != n {
		t.Error("o erro entrou na conversa")
	}
	a.advisorCommand("off")
	if a.adv.model != "" || exists(a.advisorFile()) {
		t.Error("off não desligou")
	}
}

func TestTranscript(t *testing.T) {
	a := testApp(t)
	a.msgs = []msg{{Role: "user", Content: "PEDIDO"}}
	for range 100 {
		a.msgs = append(a.msgs, msg{Role: "tool", Content: strings.Repeat("y", 9000)})
	}
	a.msgs = append(a.msgs, msg{Role: "assistant", Content: "FIM", Reasoning: "PENSAMENTO"})
	s := a.transcript()
	if len(s) > maxTranscript+1000 || !strings.HasPrefix(s, "## Usuário\nPEDIDO") || !strings.HasSuffix(s, "FIM") || strings.Contains(s, "PENSAMENTO") {
		t.Error(len(s), s[:80])
	}
}
