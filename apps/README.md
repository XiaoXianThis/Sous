# apps

Each subdirectory is an independent app that follows its own language's conventions.

## Rules

- Ask the user before creating an app. Use a kebab-case name.
- Create it with `wok new <name>`. Without wok, create `apps/<name>/AGENTS.md` from the template below and add the app to the list.
- Before working in an app, read its `AGENTS.md`.
- Apps never reference each other's source. Allowed dependencies are listed in the root `AGENTS.md`, section 4.

## Apps

| app | purpose | stack | depends on |
|---|---|---|---|
| core | 独立的本机与托管 Hub、Sous ACP 主管、沙盒与云工作机 | Go, SQLite | 通过 `build/web` 提供工作台 |
| web | Hub 同源工作台：聊天、项目、任务、记忆、设置 | React | core（契约 core-hub-http、core-desktop-sandbox-dispatch、core-cloud-work、core-external-mcp） |
| desktop | 桌面本机工作台、原生登录和可选沙盒审阅 | Go, Wails v3 | core（build/core 的 `sous`、可选 `sous-sandbox`；契约 core-hub-http、core-sandbox-cli、core-desktop-sandbox-dispatch）、web（`build/web`） |
| site | 官网 + 文档站 | Astro, Tailwind CSS | none |
| bot-workspace | 独立多 Bot 聊天工作台 | Flutter、Dart、SQLite、OMP | none |

## App AGENTS.md template

`wok new` copies the block below, replacing `<name>`. Edit it to change what new apps start with.

```markdown
# <name>

- Purpose:
- Stack:
- Depends on: none

## Tasks

Commands run in `apps/<name>/`. Leave a command empty to use what `wok` detects; `wok ls <name>` shows the result.

| task | command | windows |
|---|---|---|
| install | | |
| dev | | |
| test | | |
| build | | |

## Conventions
```
