package main

// O que aparece na tela durante uma consulta: uma caixa ao vivo com o que o conselheiro está lendo e escrevendo.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// consultation é uma consulta e como mostrá-la.
type consultation struct {
	title, ask string // cabeçalho; pergunta mostrada (vazia no supervisor)
	kind       string // tipo de consulta, no registro de gasto
	question   string // o que vai para o modelo
	lines      int    // linhas da resposta na caixa; 0 = nenhuma
	review     bool   // a resposta começa com um veredito
}

// usage é o gasto total da consulta. In não inclui o que veio do cache.
type usage struct {
	In         int     `json:"input"`
	CacheWrite int     `json:"cache_write"`
	CacheRead  int     `json:"cache_read"`
	Out        int     `json:"output"`
	USD        float64 `json:"usd,omitempty"` // preço de API equivalente; só o Claude informa
}

// progress lê os eventos JSON do CLI enquanto eles chegam. Write roda em outra goroutine.
type progress struct {
	mu     sync.Mutex
	cwd    string
	start  time.Time
	line   []byte
	steps  []string
	now    string // o que está fazendo agora
	text   string // resposta parcial
	answer string
	fail   string
	usage  usage
	raw    capped // o que não era evento, para explicar um erro
}

func (p *progress) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.line = append(p.line, b...)
	for {
		i := bytes.IndexByte(p.line, '\n')
		if i < 0 {
			return len(b), nil
		}
		p.event(p.line[:i])
		p.line = p.line[i+1:]
	}
}

// end trata uma última linha sem \n.
func (p *progress) end() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.line) > 0 {
		p.event(p.line)
		p.line = nil
	}
}

var shellWrap = regexp.MustCompile(`^\S*sh -l?c '?((?s:.*?))'?$`)

func (p *progress) event(l []byte) {
	var e struct {
		Type, Result, Message string
		IsError               bool    `json:"is_error"`
		USD                   float64 `json:"total_cost_usd"`
		Usage                 struct {
			In     int `json:"input_tokens"`
			Out    int `json:"output_tokens"`
			Write  int `json:"cache_creation_input_tokens"` // claude
			Read   int `json:"cache_read_input_tokens"`
			WriteX int `json:"cache_write_input_tokens"` // codex: já somados em input_tokens
			ReadX  int `json:"cached_input_tokens"`
		}
		Event struct { // claude: pedaços da resposta
			Type  string
			Block struct{ Type string } `json:"content_block"`
			Delta struct{ Text string }
		}
		Item  struct{ Type, Text, Command string } // codex
		Error struct{ Message string }
	}
	// "message" é texto no codex e objeto no claude: um erro só de tipo não perde o resto
	err := json.Unmarshal(l, &e)
	if _, ok := err.(*json.UnmarshalTypeError); err != nil && !ok || e.Type == "" {
		p.raw.Write(append(bytes.Clone(l), '\n'))
		return
	}
	if u := e.Usage; u.In+u.Out > 0 {
		p.usage = usage{u.In - u.WriteX - u.ReadX, u.Write + u.WriteX, u.Read + u.ReadX, u.Out, e.USD}
	}
	switch e.Type {
	case "stream_event":
		switch e.Event.Type {
		case "message_start":
			p.now = "Thinking"
		case "content_block_start":
			if e.Event.Block.Type == "text" {
				p.now, p.text = "Writing", ""
			}
		case "content_block_delta":
			p.text += e.Event.Delta.Text
		}
	case "assistant":
		var m struct {
			Message struct {
				Content []struct {
					Type, Name string
					Input      struct {
						Path    string `json:"file_path"`
						Pattern string
					}
				}
			}
		}
		json.Unmarshal(l, &m)
		for _, c := range m.Message.Content {
			if c.Type == "tool_use" {
				p.step(map[string]string{"Read": "Read", "Grep": "Searched", "Glob": "Listed"}[c.Name], c.Input.Path+c.Input.Pattern)
			}
		}
	case "result":
		if e.IsError {
			p.fail = e.Result
		} else {
			p.answer = e.Result
		}
	case "turn.started":
		p.now = "Thinking"
	case "item.started":
		if e.Item.Type == "command_execution" {
			p.step("Ran", shellWrap.ReplaceAllString(e.Item.Command, "$1"))
		}
	case "item.completed":
		if e.Item.Type == "agent_message" { // a última é a resposta
			p.text, p.answer = e.Item.Text, e.Item.Text
		}
	case "error", "turn.failed":
		p.fail = strings.TrimSpace(e.Message + e.Error.Message)
	}
}

func (p *progress) step(verb, arg string) {
	if rel, err := filepath.Rel(p.cwd, arg); err == nil && filepath.IsAbs(arg) && !strings.HasPrefix(rel, "..") {
		arg = rel
	}
	if verb == "" {
		verb = "Used a tool"
	}
	p.steps = append(p.steps, strings.TrimSpace(verb+" "+strings.Join(strings.Fields(arg), " ")))
	p.now, p.text = "Thinking", ""
}

func (p *progress) info() string {
	s := dur(time.Since(p.start))
	if p.usage.Out > 0 {
		s += fmt.Sprintf(" · %d tokens", p.usage.Out)
	}
	return s
}

// box desenha a consulta. foot vazio = ainda em andamento.
func (p *progress) box(q consultation, body []string, foot string) string {
	w, _ := size()
	bar := purple + "│ " + reset
	rows := []string{"", purple + "╭─ ✦ " + bold + cut(clean(q.title), w-8) + reset}
	if q.ask != "" {
		ls := wrap(clean(q.ask), w-4)
		if len(ls) > 4 {
			ls = append(ls[:4], "…")
		}
		for _, l := range ls {
			rows = append(rows, bar+l)
		}
	}
	steps := p.steps
	if n := len(steps) - 6; n > 0 {
		rows = append(rows, bar+dim+fmt.Sprintf("… %s before", plural(n, "step"))+reset)
		steps = steps[n:]
	}
	for _, s := range steps {
		rows = append(rows, bar+dim+"↳ "+cut(clean(s), w-6)+reset)
	}
	for _, l := range body {
		rows = append(rows, bar+l+reset)
	}
	if foot == "" {
		foot = dim + p.now + "… " + p.info()
	}
	return strings.Join(append(rows, purple+"╰─ "+foot+reset), "\n")
}

// live é a caixa enquanto o conselheiro trabalha, com o fim da resposta parcial.
func (p *progress) live(q consultation) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var body []string
	if t := strings.TrimSpace(p.text); t != "" {
		w, _ := size()
		body = wrap(clean(t), w-4)
		body = body[max(0, len(body)-6):]
	}
	return p.box(q, body, "")
}

// done é a caixa que fica na conversa.
func (p *progress) done(q consultation, advice string) string {
	w, _ := size()
	foot := dim + p.info()
	if q.review {
		switch verdict(advice) {
		case "fix":
			foot = red + "✗ NEEDS FIXES" + dim + " · " + p.info()
		case "ok":
			foot = green + "✓ APPROVED" + dim + " · " + p.info()
		default:
			foot = warn + "? NO CLEAR VERDICT" + dim + " · " + p.info()
		}
	}
	var body []string
	if q.lines > 0 {
		body = wrap(inline(clean(advice)), w-4)
		if more := len(body) - q.lines; more > 1 {
			body = append(body[:q.lines], dim+fmt.Sprintf("… +%d lines (ctrl+o to expand)", more))
		}
	}
	return p.box(q, body, foot)
}

// verdict lê a primeira linha da revisão: "ok", "fix" ou "" se não deu para saber.
func verdict(advice string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(advice), "\n")
	switch v := strings.ToUpper(strings.Trim(first, "*#_`: \t")); {
	case strings.HasPrefix(v, "CORRIGIR"):
		return "fix"
	case strings.HasPrefix(v, "APROVADO"):
		return "ok"
	}
	return ""
}

// adviceSummary entra na linha final do pedido, para saber se houve consulta.
func (a *app) adviceSummary() string {
	switch {
	case a.adv.model == "":
		return ""
	case a.consults == 0:
		return " · advisor not used"
	}
	who := "advisor"
	if a.adv.super {
		who = "supervisor"
	}
	return fmt.Sprintf(" · %s✦ %s %s consulted %d× (%s)", purple, who, a.adv.model, a.consults, dur(a.consultT))
}
