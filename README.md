# Harness

Agente de terminal em Go, só com a biblioteca padrão, para modelos locais servidos pelo llama.cpp (`llama-server` em modo router).

## Instalar

```bash
go install .
```

O sandbox dos comandos usa o `bwrap` (bubblewrap) e o Landlock, então só funciona no Linux.

## Usar

```bash
harness                 # usa o modelo que estiver carregado
harness -m <modelo>     # escolhe o modelo
harness -t high         # raciocínio: off, low, high, xhigh
harness -c              # retoma a última conversa usada na pasta
```

O servidor padrão é `http://127.0.0.1:9931`; para usar outro, defina `HARNESS_URL`.

Comandos que só existem dentro dele:

- `/compact` troca a conversa por um resumo feito pelo modelo. A original continua salva. O harness avisa a partir de 80% do contexto.
- `/undo` desfaz as edições de arquivo do último pedido. Vale para o que foi editado desde que o harness abriu; o que os comandos (bash) mudaram não volta.
- `/resume` abre outra conversa salva da mesma pasta.
- `/advisor` escolhe um modelo mais forte do Claude Code ou do Codex, usando o login que já existe neles. Depois, `/advisor <pergunta>` consulta esse modelo, e o modelo local também pode consultá-lo sozinho, até 3 vezes por pedido. `/advisor off` desliga. O conselheiro só lê. **Cada consulta manda a conversa para a Anthropic ou a OpenAI** e gasta o limite da sua conta.
- `/model` e `/think` trocam o modelo e o raciocínio. `low` e `high` limitam o raciocínio a 2048 e 16384 tokens; `xhigh` não tem limite.

Shift+Tab alterna os modos: perguntar, auto e plan. Dentro dele, `/help` mostra os atalhos.

Testes: `go test .`

`mermaid.min.js` é do projeto Mermaid; a licença está em `mermaid.LICENSE`.
