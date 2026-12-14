# txcript

用 Codex CLI 的 ChatGPT 登录凭证读取该账户的普通及已归档会话。可以查看完整会话、导出 JSON Lines，或在本地归档中保留历史版本。项目只使用 Go 标准库，可离线编译。

## 安装

按系统和处理器架构选择压缩包。已发布的 `v0.16.1` 支持读取、导出、全量归档和离线导入。增量同步、请求限速、持久冷却和分级帮助在当前源码中提供，可按文末步骤构建。 [GitHub Releases](https://github.com/CodexSpaceSafe-Projects/txcript/releases)

| 系统 | Intel / AMD 64 位 | ARM 64 位 |
| --- | --- | --- |
| Linux | `linux-amd64.tar.gz` | `linux-arm64.tar.gz` |
| macOS | `darwin-amd64.tar.gz` | `darwin-arm64.tar.gz`（Apple 芯片） |
| Windows | `windows-amd64.zip` | `windows-arm64.zip` |

同时下载同一版本的 `SHA256SUMS`。Linux 可直接校验当前目录中已下载的包。macOS 和 Windows 可计算单个文件的哈希，再与 `SHA256SUMS` 中的同名条目比较。以下为 `v0.16.1` 示例，文件名按实际下载选择。

```sh
# Linux
sha256sum --check --ignore-missing SHA256SUMS

# macOS
shasum -a 256 txcript-v0.16.1-darwin-arm64.tar.gz
```

```powershell
Get-FileHash -Algorithm SHA256 .\txcript-v0.16.1-windows-amd64.zip
```

解压后在该目录运行 `./txcript --version`。Windows PowerShell 使用 `.\txcript.exe --version`。

## 登录与隐私

在运行 txcript 的机器上执行 `codex login`，使用要读取聊天记录的 ChatGPT 账户登录。读取聊天记录需要 ChatGPT 账户凭证，OpenAI API Key 无法用于此流程。 [Codex 登录文档](https://learn.chatgpt.com/docs/auth)

txcript 从 `CODEX_HOME` 下的 `auth.json` 读取凭证。默认目录为 `~/.codex`，Windows 上为 `%USERPROFILE%\.codex`。如果 Codex 使用系统钥匙串，且你的环境允许文件存储，可在同一目录的 Codex `config.toml` 中设置下列配置，再运行 `codex login`。 [凭证存储说明](https://learn.chatgpt.com/docs/auth#credential-storage)

```toml
cli_auth_credentials_store = "file"
```

像保管密码一样保管 `auth.json`。在线命令只向固定地址 `https://chatgpt.com` 发起只读 HTTPS 请求，验证证书并拒绝重定向。实时归档绑定当前用户和工作区，在归档元数据中保存范围哈希。

## 快速开始

### 查看与一次性导出

```sh
./txcript list
./txcript view 11111111-1111-4111-8111-111111111111
./txcript export > conversations.jsonl
```

将示例 UUID 换为 `list` 输出中的 `id` 或 `conversation_id`。`view` 返回服务端提供的完整会话 JSON。`export` 每行写入一个完整会话对象，适合一次性保存当前可列出的会话。输出写到标准输出，错误写到标准错误，退出状态为 `0` 表示命令完成。

在 Windows PowerShell 中，将示例中的 `./txcript` 换成 `.\txcript.exe`。将 JSONL 导出到文件时，使用 `cmd.exe` 重定向可保留 UTF-8 编码。

```powershell
.\txcript.exe list
cmd.exe /d /c '.\txcript.exe export > conversations.jsonl'
```

如果导出中断，可读取旧文件中的完整记录并把结果写到新文件。

```sh
./txcript export --resume-from conversations.jsonl > conversations-resumed.jsonl
```

```powershell
cmd.exe /d /c '.\txcript.exe export --resume-from conversations.jsonl > conversations-resumed.jsonl'
```

续导重新获取会话列表，复用旧文件中仍在列表里的完整记录，再获取缺失的 UUID。复用记录沿用上次下载的版本。中断造成的残缺尾行会被略过。请选择不同的输入和输出文件，Shell 会在命令启动前清空重定向的目标文件。

### 长期归档

```sh
./txcript archive sync chat-archive
./txcript archive status chat-archive
```

第一次同步会初始化目录。对同一账户和工作区使用同一目录，可以持续保存服务端返回的消息树、分支、当前节点、元数据和附件引用。历史版本会保留，附件文件需另行备份。`sync` 和 `import` 将结果写入指定目录，使用 `status` 查看结果。

### 离线导入

```sh
./txcript archive import imported-archive conversations.jsonl
./txcript archive status imported-archive
```

`import` 接收 `txcript export` 生成的常规 UTF-8 JSONL 文件，无需登录或联网。为来源未验证的导入记录使用单独的目录。重复导入相同记录会跳过，相同会话的不同版本仍会保留。无效、超出 128 MiB 或写入残缺的行会报告行号，已成功导入的记录会保留。修正文件后可重新运行导入。

## 命令与帮助

| 命令 | 作用与输出 |
| --- | --- |
| `txcript list [--from chatgpt]` | 输出普通及已归档会话的去重摘要，格式为 JSON 数组。 |
| `txcript view UUID [--from chatgpt]` | 输出指定会话的完整 JSON。 |
| `txcript export [--resume-from FILE]` | 输出 JSON Lines，每行一个会话。可读取先前输出以续导。 |
| `txcript archive sync [OPTIONS] DIR` | 在线同步到指定的实时归档。默认做全量核对。 |
| `txcript archive import DIR FILE` | 将已有 JSONL 文件导入指定的离线归档。 |
| `txcript archive status DIR` | 只读查看实时或离线归档状态，输出 JSON。 |
| `txcript --version` | 输出当前二进制的版本。 |
| `txcript help [COMMAND …]` | 显示通用帮助或指定命令的帮助。 |

`--from chatgpt` 和 `--from=chatgpt` 是 `list`、`view` 的兼容写法。在线读取需要登录，`archive import`、`archive status`、`--version` 和帮助可在离线时运行。

直接运行 `txcript`、`txcript --help` 或 `txcript -h` 显示总览。`help` 可以指定 `list`、`view`、`export` 或 `archive`，也可指定归档子命令。`txcript archive help sync` 和 `txcript help archive sync` 显示同一份帮助。末尾的 `--help` 或 `-h` 可查看对应命令的帮助。

```sh
./txcript --help
./txcript help export
./txcript help archive sync
./txcript archive import -h
```

## 归档同步选项

将选项写在归档目录 `DIR` 之前。

| 选项 | 默认值 | 行为 |
| --- | --- | --- |
| `--incremental` | 关闭 | 根据最近获取详情时保存的摘要判断哪些会话需要重新读取详情。 |
| `--max-requests N` | `100` | 单次运行的 HTTP 请求尝试次数上限。分页、详情读取、缺席复核及重试均计入。`0` 表示不限次数。 |
| `--request-interval DURATION` | `2s` | 同一次运行中，发起 HTTP 请求的最小间隔。支持 `500ms`、`5s`、`1m` 等写法，`0` 表示不加间隔。 |

```sh
./txcript archive sync --incremental --max-requests 60 --request-interval 5s chat-archive
```

### 全量、增量与续跑

每个新轮次都会完整列出普通和已归档会话。默认全量核对逐条获取详情，即使会话更新时间相同，也会比较内容。增量模式会复用仍可见且摘要未变化的记录。新会话、摘要变化或缺少可用更新时间的会话会获取详情。日常可运行增量同步，在未完成轮次结束后，定期运行不带 `--incremental` 的 `archive sync` 检查摘要未反映的变化。

达到请求额度或中断时，已保存的进度会保留。重新运行同一目录时，程序沿用未完成轮次的全量或增量模式，重新读取两类列表，并复用该轮已成功保存且仍匹配的记录。额度用尽时命令以非零状态退出。每次运行的额度需要覆盖两类列表的完整分页，并为剩余详情或复核留出请求数。

### 限流与缺席标记

归档同步收到 HTTP `429` 后立即停止，并在当前归档记录冷却时间。冷却依据服务端的 `Retry-After` 秒数或日期，缺少可用值时为 60 秒。重启后同一目录仍遵守该时间，可用 `archive status` 的 `cooldown_until` 确认何时继续。

如果历史会话从两类列表中消失，程序会直接获取详情复核。一个完整轮次收到 `404` 或 `410` 的复核结果后，状态记为 `missing`。连续两个独立完成的轮次都取得证据后，状态记为 `tombstone`，表示会话持续不可见。历史版本保留在本地。会话重新出现且成功读取后恢复为 `present`。缺席证据仅在轮次完整结束时生效。

### 归档状态和文件

`archive status` 输出 `pending_round` 和 `conversations`。有冷却记录时也会输出 UTC 时间 `cooldown_until`。每个会话包含 `id`、`state`、`current_sha`、`missing_count` 和 `versions`。`state` 为 `present`、`missing`、`tombstone` 或 `imported`。每个版本记录包含原文哈希 `raw_sha256`、忽略 JSON 排版空白的内容哈希 `content_sha256`，以及来源 `source`（`live` 或 `import`）。

归档目录的 `journal.jsonl` 记录轮次、状态及版本引用。可用 `current_sha` 在 `objects/<SHA>.json` 下找到当前版本，同一对象也可被多个版本记录引用。单条详情最多 128 MiB。

归档和普通导出都包含明文对话。归档在 Linux 和 macOS 上创建权限为 `0700` 的目录和 `0600` 的文件，已有的归档目录和文件也必须为当前用户私有。Windows 上归档继承父目录的访问控制权限。

## 排查问题

| 现象 | 处理方式 |
| --- | --- |
| 找不到 `auth.json`、已使用 API Key 登录或凭证过期 | 检查上面的凭证目录和存储方式，运行 `codex login` 并选择 ChatGPT 登录。HTTP `401` 时，txcript 会尝试重新读取本地凭证并使用符合当前账号的新令牌。实时归档还要求同一用户和工作区。 |
| `archive request budget ... exhausted` | 重新运行同一目录。若列表分页已耗尽额度，提高 `--max-requests`。 |
| `archive cooldown until ...` | 查看 `archive status` 的 `cooldown_until`，到期后再同步该归档。 |
| `archive is already in use` | 等待同一目录中的归档命令退出，再执行命令。 |
| 归档目录权限过宽或路径为符号链接 | 使用当前用户的真实私有目录。已有目录及其中的归档文件也需满足权限要求。 |
| `export` 报告跳过会话 | 单条详情返回 `404`、`410` 或超过 128 MiB 时会跳过，最终在标准错误报告数量和部分 UUID，并返回非零退出状态。 |

临时网络故障、传输中断及 HTTP `408`、`500`、`502`、`503`、`504` 最多尝试三次。`list`、`view` 和 `export` 收到 `429` 时也按该规则重试。对于这些会重试的请求，若服务端要求等待超过 30 秒，命令会停止并提示等待时间。

HTTP `403`、重定向和证书错误会立即返回。重复分页、JSON 结构变化或详情中的 UUID 异常也会停止相关操作。在线读取依赖 ChatGPT 的私有网页接口，服务端可能调整权限或响应。访问持续失败时，可申请官方数据导出，作为独立备份。 [ChatGPT 数据导出说明](https://help.openai.com/en/articles/7260999-exporting-your-chatgpt-history-and-data)

## 从源码构建和测试

安装 Go 1.22 或更新版本。在项目目录运行。Linux 和 macOS 使用下列命令离线构建及验证。

```sh
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off CGO_ENABLED=0 go build -o txcript .
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go test ./...
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go vet ./...
```

Windows PowerShell 使用下列命令。

```powershell
$env:GOTOOLCHAIN = 'local'
$env:GOPROXY = 'off'
$env:GOSUMDB = 'off'
$env:CGO_ENABLED = '0'
go build -o txcript.exe .
go test ./...
go vet ./...
```

测试使用本地模拟服务和测试凭证。直接构建的二进制显示 `txcript dev`，Release 中的二进制显示对应版本标签。

## 发布新版本

在要发布的提交上创建并推送 `vX.Y.Z` 标签。GitHub Actions 会在 Linux、macOS 和 Windows 上执行回归测试，构建六个平台的压缩包，再校验 SHA-256 并发布到 Releases。 [发布工作流](.github/workflows/release.yml)

```sh
git tag -a v0.16.2 -m "Release v0.16.2"
git push origin v0.16.2
```

如果已有标签需要补跑，在 GitHub Actions 的 **Release** 工作流里选择 `main` 并填写 `release_tag`。工作流会构建该标签指向的提交。

[Apache-2.0 许可证](LICENSE)
