package main

import (
	"encoding/json"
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
	claude := "#!/bin/sh\necho \"claude $@\" >> " + log + "\ncat >> " + log + "\n[ -e " + d + "/fail ] && { echo sem login; exit 1; }\necho '{\"type\":\"result\",\"result\":\"conselho-claude\"}'\n"
	codex := `#!/bin/sh
[ "$1" = debug ] && { echo '{"models":[{"slug":"gpt-x","visibility":"list"},{"slug":"oculto","visibility":"hide"}]}'; exit; }
echo "codex $@" >> ` + log + `
cat >> ` + log + `
echo "segredo:$(cat ` + a.home + `/segredo/chave 2>/dev/null)" >> ` + log + `
echo '{"type":"item.completed","item":{"type":"agent_message","text":"conselho-codex"}}'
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
	go func() {
		for range 2 { // nível e modo
			time.Sleep(1300 * time.Millisecond)
			a.keys <- key{"text", "1"}
		}
	}()
	a.advisorCommand("opus")
	b := testApp(t)
	b.state = a.state
	b.loadAdvisor()
	if b.adv != (advisor{"claude", "opus", "low", false}) || !strings.Contains(string(b.body()), `"name":"advisor"`) {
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

	a.adv = advisor{"codex", "gpt-x", "max", false}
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
	a.adv = advisor{"claude", "opus", "low", false}
	p := strings.Split(os.Getenv("PATH"), ":")[0]
	put(t, filepath.Join(p, "fail"), "")
	n := len(a.msgs)
	if _, _, err := a.consult(consultation{question: "x"}); err == nil || !strings.Contains(err.Error(), "sem login") {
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

// fakeSupervisor responde cada consulta com a próxima linha de replies; "FALHA" sai com erro.
func fakeSupervisor(t *testing.T, a *app, replies ...string) (asked func() []string) {
	d := t.TempDir()
	for i, r := range replies {
		if r != "FALHA" {
			b, _ := json.Marshal(map[string]string{"type": "result", "result": r})
			r = string(b)
		}
		put(t, d+"/r"+string(rune('0'+i)), r)
	}
	put(t, d+"/claude", "#!/bin/sh\nn=$(ls "+d+" | grep -c '^q')\ncat > "+d+"/q$n\nr=$(cat "+d+"/r$n)\n[ \"$r\" = FALHA ] && exit 1\nprintf '%s' \"$r\"\n")
	os.Chmod(d+"/claude", 0o755)
	t.Setenv("PATH", d+":"+os.Getenv("PATH"))
	a.adv = advisor{"claude", "opus", "low", true}
	return func() (out []string) {
		for i := range 9 {
			if b, err := os.ReadFile(d + "/q" + string(rune('0'+i))); err == nil {
				_, q, _ := strings.Cut(string(b), "# Pergunta\n")
				out = append(out, q)
			}
		}
		return out
	}
}

const wrote = `TOOL{"path":"nota.txt","content":"x"}`

func TestSupervisor(t *testing.T) {
	a := testApp(t)
	asked := fakeSupervisor(t, a, "comece pelo teste", "**CORRIGIR**\nfaltou y", "APROVADO\nok")
	bodies := fakeModel(t, wrote, "pronto", "corrigido")
	if !a.turn("crie a nota") {
		t.Fatal("aprovado e não concluiu")
	}
	q := asked()
	if len(q) != 3 || !strings.HasPrefix(q[0], guideAsk) || !strings.HasPrefix(q[1], reviewAsk+"crie a nota\n") || !strings.Contains(q[1], "nota.txt") {
		t.Fatalf("%d consultas: %q", len(q), q)
	}
	if !strings.Contains((*bodies)[0], "comece pelo teste") || len(*bodies) != 3 || !strings.Contains((*bodies)[2], "faltou y") {
		t.Error("a orientação ou a correção não chegou ao modelo local")
	}
	if ss := a.sessions(); ss[0].first != "crie a nota" {
		t.Errorf("a orientação aparece como texto do usuário: %q", ss[0].first)
	}
}

func TestSupervisorLimits(t *testing.T) {
	a := testApp(t) // só conversa: orienta, mas não há trabalho para revisar
	asked := fakeSupervisor(t, a, "Siga.")
	fakeModel(t, "oi!")
	if !a.turn("oi") || len(asked()) != 1 {
		t.Error("conversa:", asked())
	}

	a = testApp(t) // nunca aprova: para e avisa
	asked = fakeSupervisor(t, a, "Siga.", "CORRIGIR\n1", "CORRIGIR\n2", "CORRIGIR\n3")
	fakeModel(t, wrote, "pronto")
	if a.turn("crie") || len(asked()) != 4 {
		t.Error("disse que terminou sem aprovação:", len(asked()))
	}

	a = testApp(t) // sem resposta: só segue sem ele se o usuário mandar
	asked = fakeSupervisor(t, a, "FALHA")
	fakeModel(t, wrote, "pronto")
	go func() { time.Sleep(1300 * time.Millisecond); a.keys <- key{"text", "2"} }()
	if !a.turn("crie") || len(asked()) != 1 {
		t.Error("dispensado neste pedido:", len(asked()))
	}
	asked = fakeSupervisor(t, a, "FALHA")
	n := len(a.msgs)
	go func() { time.Sleep(1300 * time.Millisecond); a.keys <- key{"text", "3"} }()
	if a.turn("crie") || len(a.msgs) != n+2 {
		t.Error("não parou")
	}
}

func TestUsageLog(t *testing.T) {
	a := testApp(t)
	fakeSupervisor(t, a, "Siga.", "APROVADO", "FALHA")
	fakeModel(t, wrote, "pronto")
	a.turn("crie")
	a.consult(consultation{kind: "you asked", question: "x"})
	b, _ := os.ReadFile(a.state + "/advisor-usage.jsonl")
	ls := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(ls) != 3 || !strings.Contains(ls[0], `"kind":"before starting","result":"answered"`) || !strings.Contains(ls[1], `"kind":"final review","result":"ok"`) || !strings.Contains(ls[2], `"result":"failed"`) {
		t.Errorf("%s", b)
	}
	// o Claude conta o cache à parte; o Codex, dentro de input_tokens
	for l, want := range map[string]usage{
		`{"type":"result","result":"x","total_cost_usd":0.5,"usage":{"input_tokens":4,"cache_creation_input_tokens":20,"cache_read_input_tokens":90,"output_tokens":7}}`: {4, 20, 90, 7, 0.5},
		`{"type":"turn.completed","usage":{"input_tokens":125,"cached_input_tokens":96,"cache_write_input_tokens":9,"output_tokens":5}}`:                                 {20, 9, 96, 5, 0},
	} {
		p := &progress{}
		p.Write([]byte(l + "\n"))
		if p.usage != want {
			t.Errorf("%+v", p.usage)
		}
	}
}

func TestProgress(t *testing.T) {
	p := &progress{cwd: "/p", start: time.Now()}
	for _, s := range []string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"/p/a.go"}}]}}` + "\n",
		`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"text"}}}` + "\n" + `{"type":"stream_ev`, // chega picado
		`ent","event":{"type":"content_block_delta","delta":{"text":"CORRI"}}}` + "\n",
	} {
		p.Write([]byte(s))
	}
	q := consultation{title: "Supervisor", lines: 5, review: true}
	if s := p.live(q); !strings.Contains(s, "↳ Read a.go") || !strings.Contains(s, "CORRI") || !strings.Contains(s, "Writing…") {
		t.Error(s)
	}
	p.Write([]byte(`{"type":"result","result":"CORRIGIR\nx","usage":{"output_tokens":7}}` + "\n"))
	if s := p.done(q, p.answer); !strings.Contains(s, "NEEDS FIXES") || !strings.Contains(s, "7 tokens") {
		t.Error(s)
	}

	p = &progress{cwd: "/p", start: time.Now()}
	p.Write([]byte(`{"type":"item.started","item":{"type":"command_execution","command":"/usr/bin/bash -lc 'cat a.go'"}}
{"type":"error","message":"sem limite"}
nada disso é JSON`))
	p.end()
	if len(p.steps) != 1 || p.steps[0] != "Ran cat a.go" || p.fail != "sem limite" || !strings.Contains(string(p.raw.b), "nada disso") {
		t.Errorf("%q %q %q", p.steps, p.fail, p.raw.b)
	}
}
