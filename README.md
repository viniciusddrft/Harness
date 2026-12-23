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
harness -c              # retoma a última conversa da pasta
```

O servidor padrão é `http://127.0.0.1:9931`; para usar outro, defina `HARNESS_URL`.

Shift+Tab alterna os modos: perguntar, auto e plan. Dentro dele, `/help` mostra os atalhos.

`mermaid.min.js` é do projeto Mermaid; a licença está em `mermaid.LICENSE`.
