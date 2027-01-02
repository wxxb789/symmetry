<div align="center">

<img src="docs/assets/symmetry-banner.png" alt="Symmetry —— 面向工程工作的持久化、自托管智能体编排与执行平台，原生支持编码智能体适配器" width="100%">

# Symmetry

**面向真实工程工作的自托管 AI 编码智能体控制平面。**

[![CI](https://github.com/wxxb789/symmetry/actions/workflows/ci.yml/badge.svg)](https://github.com/wxxb789/symmetry/actions/workflows/ci.yml)
[![状态: v0.3.0 已发布](https://img.shields.io/badge/status-v0.3.0%20released-blue.svg)](#项目状态)
[![许可证: MIT](https://img.shields.io/badge/license-MIT-yellow.svg)](LICENSE)
[![Elixir 1.20](https://img.shields.io/badge/Elixir-1.20-4B275F?logo=elixir&logoColor=white)](https://elixir-lang.org/)
[![Go 1.27](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![PostgreSQL 18](https://img.shields.io/badge/PostgreSQL-18-4169E1?logo=postgresql&logoColor=white)](https://www.postgresql.org/)

[English](README.md) | [简体中文](README_zh-cn.md)

</div>

---

Symmetry 是一个**团队原生的工程控制平面与协作工作区**，面向 AI 编码智能体。它由一个自托管的 Elixir/Phoenix 控制平面和一台部署在每位工程师机器上的轻量 Go 守护进程组成，把孤立的编码智能体会话转化为持久、可审计、可共享的工程工作。

它不是又一个聊天外壳。Symmetry 将**编排策略**与**机器本地执行**分离：控制平面掌握认证、授权、Workroom、运行栅栏与 PostgreSQL 状态，守护进程则通过原生协议监督已安装的编码智能体 CLI——**Codex**、**Claude Code**、**GitHub Copilot CLI**、**OMP**、**Pi**、**OmO**、**OpenCode**、**DSH** 与 **Antigravity**——而不是把它们塞进最低公分母式的方言。

> **项目状态：** Symmetry v2（`0011`–`0031`）已合并并验证。当前版本为 **`0.3.0`**（标签 `v0.3.0`），新增 TypeSpec / OpenAPI 3.1 / JSON Schema Draft 2020-12 协议层、控制平面与守护进程深度重构（`Execution.Fence`、`Worktrees.Occupancy`、`internal/harness`、`internal/supervise`、`RecordDecoder`、基于仅限属主本地 IPC 的常驻 `symmetryd serve`）以及一等 GitHub Copilot CLI 支持，按零人工自动化验证政策验收；真实 Microsoft Entra 租户点击验证仍未执行，作为已披露的外部环境缺口保留。

## 目录

- [为什么选择 Symmetry](#为什么选择-symmetry)
- [架构](#架构)
- [工程门户](#工程门户)
- [认证](#认证)
- [编码智能体监督](#编码智能体监督)
- [外部副作用与自动化](#外部副作用与自动化)
- [技术栈](#技术栈)
- [快速开始](#快速开始)
- [配置与协议](#配置与协议)
- [平台支持](#平台支持)
- [项目状态](#项目状态)
- [仓库结构](#仓库结构)
- [文档](#文档)
- [贡献](#贡献)
- [许可证](#许可证)

## 为什么选择 Symmetry

- **持久化执行，而非长期存活终端。** 任务、运行、租约、代际、栅栏与命令都持久化在 PostgreSQL 中。控制平面重启后会重建协调状态；守护进程重启后会进行对账，而不是丢失工作。
- **机器本地凭据留在本地。** 仓库凭据、智能体二进制、工作区路径与环境白名单都位于执行机器上。原生 `git`、`gh` 与 `az` 在工作所在处完成认证；控制平面绝不存储 provider 令牌。
- **每次运行只有一个所有者。** 每次运行变更都由运行时 epoch、run、generation、claim 与 lease 共同授权，并为终止转换与命令确认保留独立宽限期。更新的代际总是胜出。
- **协作无需复制粘贴。** Workroom 提供受限线程、Human Relay、同一工作区内的智能体切换与快照转发，每个驾驶位背后都有物理 `(instance_id, worktree_id)` 写者锁。
- **零密钥 Microsoft Entra ID。** 浏览器登录使用服务端绑定的 PKCE 事务；守护进程注册使用 Device Code Flow，只兑换委派式 v2 API 令牌。没有共享静态 operator 或 enrollment 密钥。
- **证据绑定的工作。** 运行会呈现结果、发现、产物与交付状态，同时保留原始历史用于调试。模型可以提议，由确定性策略接受。

## 架构

```mermaid
flowchart LR
    OP["团队<br/>门户 + Workroom"] -->|"HTTP /api/v2<br/>Phoenix Channels"| CP["控制平面<br/>Elixir / Phoenix / OTP"]
    CP -->|"权威状态"| DB[("PostgreSQL 18<br/>任务 · 运行 · 租约 · 归档")]
    CP <-->|"唤醒提示 + HTTP 转换"| DM["symmetryd<br/>Go · Linux / Windows"]
    DM -->|"租约 · 栅栏 · 进程树"| H["原生 Harness 适配器"]
    H --> CX["Codex"]
    H --> CL["Claude Code"]
    H --> PI["pi"]
    H --> OC["OpenCode"]
    H --- WS["机器本地工作区、<br/>仓库与智能体凭据"]
```

本仓库是一个小型 monorepo，包含两个可独立部署的服务：

- **`control/`** —— Elixir/OTP/Phoenix **控制平面**。它拥有认证、Workroom、任务、GDD 运行、运行栅栏、会话归档搜索与 Team Dreaming。
- **`daemon/`** —— Go **实例监督器**（`symmetryd`）。它注册机器，用单写者 SQLite WAL 数据库持久化 outbox/恢复状态，并监督已安装的编码智能体 CLI，而不实现自己的智能体循环。
- **`contracts/`** —— 以 **TypeSpec**（`contracts/spec/`）为规范源，生成 OpenAPI 3.1 和 **JSON Schema Draft 2020-12**；Elixir、Go 与 TypeScript 均先执行严格的 raw-JSON 扫描，再按生成的契约验证。
- **`frontend/`** —— **Solid 2.0** 门户，使用 Vite 8 构建并写入 `control/priv/static/portal/`，由单一 release 二进制提供。
- **PostgreSQL 18** 是控制状态、运行栅栏、归档搜索与 Dreaming 声明的权威存储。

控制平面从不直接执行编码智能体，守护进程也从不拥有共享编排真相。跨语言契约记录在[设计决策](docs/design/README.md)与[架构与认证](docs/design/architecture-and-auth.md)。

## 工程门户

`/portal` 提供构建后的 **Solid 2.0** 应用：

- **Workroom** —— 受限线程、实时轮次时间线、产物侧栏、Human Relay 与驾驶权交接。
- **Board** —— 项目与任务，带显式启动、指导、暂停、接管与重试控制。
- **Sessions & Dreaming** —— 可搜索的团队会话归档、来源召回与带归属的 Team Dreaming 提议。
- **Fleet Console** —— 实例、Harness Bundle、漂移与能力矩阵。

服务端掌握授权与转换策略；SPA 只渲染服务端状态。门户命令具备幂等性，不可信 Markdown 在渲染前会被清洗。

## 认证

Symmetry v2 使用**零密钥 Microsoft Entra ID**：

- **浏览器：** 服务端绑定的登录事务，采用 SPA authorization code + PKCE。`id_token` 写入 `HttpOnly` 会话 Cookie；令牌绝不进入浏览器存储。
- **守护进程：** Device Code Flow 兑换**委派式 v2 API access token**，其 scope 包含 `Instance.Enroll`。浏览器 ID token 与守护进程 API 令牌绝不可互换。
- **凭据：** `user_session`、`instance_token`、`run_token` 与 `recall_mcp_token` 在每次 HTTP、WebSocket、MCP 与 run 使用时都会重新检查过期时间、`users.disabled_at IS NULL`、父凭据吊销与有界组校验。

生产环境拒绝以下情况启动：存在 dev 认证绕过、Entra ID 为空、公共来源不安全，或未指定 Cloak 主密钥 id。

## 编码智能体监督

守护进程监督已安装的 CLI，而不实现自己的智能体循环。每个适配器都会探测已安装二进制，并声明诚实的运行时 Capability Matrix；不支持的控制会以失败关闭。v2 已退役精确二进制 SHA-256 晋级门。

- 受管 **Harness Bundle** 同步把 Skills、Rules、MCP 与 profile 投影到 Symmetry 自有路径，不覆盖用户管理的文件；可执行 Skill 与 stdio MCP 定义需要显式批准。
- **预发送清洗器**在每次 WebSocket 增量、outbox 写入、归档上传与 MCP 回复之前运行；无法解析的分块会被扣留，而不是泄漏。
- 物理 `(instance_id, worktree_id)` 写者锁协调 Symmetry 管理的运行；它不假装锁住开发者自己的编辑器。
- 进程生命周期使用 Windows Job Object 或 POSIX 进程组，并以持久 `WaitStopped` 证明支撑智能体切换。

## 外部副作用与自动化

- **GDD（可选）** —— driver 把一个经团队批准的 skill 和一条指令授权给 Workroom 里的 agent，agent 在普通 turn 中工作，直到完成或 driver 收回控制。具体流程（包括 commit 和 PR）由 skill 决定。目前代码仍是固定的 Implement → Simplify → Review → Gates → PR 流水线，门户尚无启动入口；[ADR-0007](docs/adr/0007-teamwork-core-and-automation-plugins.md) 将替换它。
- **原生 VCS** —— 外部副作用通过实例上的 `git`、`gh` 与 `az` 执行，配合全状态 `action_key` 对账与 PR source-ref 实时读回。
- **PR review 自动化** —— webhook/CRM 触发在外部隔离的 automation profile 中执行，只消费导出的证据包与窄化发布凭据。它将移入一个可选插件（ADR-0007）。
- **Webhook** —— GitHub HMAC 与 Azure DevOps Basic service hook 将 `webhook_deliveries` 与对应 Oban 作业写入同一 PostgreSQL 事务。

## 技术栈

| 层 | 技术 |
| --- | --- |
| 控制平面 | Elixir 1.20、Erlang/OTP 29、Phoenix 1.8、Ecto、Oban、Bandit |
| 执行守护进程 | Go 1.27、原生 CLI 监督、Windows Job Objects / POSIX 进程组、modernc SQLite WAL |
| 状态 | PostgreSQL 18（权威）、Phoenix Channels 仅用于唤醒提示 |
| 契约 | TypeSpec、OpenAPI 3.1、JSON Schema Draft 2020-12、严格 raw-JSON 扫描器、`jsv` / `jsonschema/v6` / `Ajv2020` |
| 门户 | Solid 2.0、Vite 8、Tailwind 4、`@ui-sdk` primitives |
| 部署 | 开发用 Docker Compose；生产用 Traefik v3 TLS 边缘（四种 TLS 模式）或自带反向代理 + GHCR 镜像；AKS、EKS、GKE、ACK 使用云中立 Helm chart |
| 验证 | PostgreSQL 18 上的 ExUnit、`go test -race`、`pnpm contracts:check`、`pnpm --filter @symmetry/frontend build`、全栈容器 smoke |

## 快速开始

前置条件：`control/` 需要 **Elixir 1.20 / Erlang OTP 29**，`daemon/` 需要 **Go 1.27**，`frontend/` 与 `contracts/` 需要 **Node 26 + pnpm 12.17**，以及 **PostgreSQL 18**（或兼容版本）。容器路径需要安装带 Compose 的 Docker。

### 发布产物

标签发布（`v*`）由 `.github/workflows/release.yml` 产出：

- `symmetryd_<version>_linux_amd64.tar.gz`、`symmetryd_<version>_darwin_arm64.tar.gz`、`symmetryd_<version>_windows_amd64.zip`，以及 `SHA256SUMS`。
- `ghcr.io/wxxb789/symmetry-control:<version>` —— 生产控制平面镜像。
- `ghcr.io/wxxb789/symmetryd:<version>` —— 守护进程镜像（默认执行 `status`）。
- `ghcr.io/wxxb789/symmetry-solo:<version>` —— 真实 PostgreSQL 18 与控制平面同处一个容器、共用同一个持久卷（稳定标签附带 `:latest`）。

`workflow_dispatch` 执行同样的构建但不发布。运行下载的守护进程归档前请先校验：

```sh
sha256sum -c SHA256SUMS --ignore-missing
```

### Docker Compose（可信本地开发）

`compose.yaml` 是可信本地栈：PostgreSQL 18、迁移容器，以及运行在 `http://localhost:4000`（绑定 `127.0.0.1:4000`）的生产 control release。构建过程会把 Solid 门户编译进 release。release 以 `MIX_ENV=prod` 运行，因此即使本地使用也需要非空 Entra ID。

注册一个 Microsoft Entra 应用：

- **Single-page application** 重定向 URI `http://localhost:4000/portal/auth/callback`（Entra 拒绝浏览器 PKCE POST 使用 Web/Public-client 重定向 URI）；
- 启用 **Allow public client flows** 以支持 RFC 8628 守护进程注册；
- 暴露 API scope `api://<client_id>/Instance.Enroll`，并在应用清单中设置 `api.requestedAccessTokenVersion: 2`。

```sh
export ENTRA_TENANT_ID="00000000-0000-0000-0000-000000000000"
export ENTRA_CLIENT_ID="00000000-0000-0000-0000-000000000000"
docker compose config
docker compose up --build
# 打开 http://localhost:4000/portal
docker compose down
```

守护进程刻意不运行在该栈中：注册必须访问 loopback 控制平面来源，因此请在宿主机运行 `symmetryd enroll --control http://localhost:4000`。PostgreSQL 数据保存在 `postgres_data` 卷中；仅在有意删除数据时使用 `docker compose down -v`。

### 本地开发

启动 PostgreSQL 18，然后在不同终端运行各服务：

```sh
cd control
mix deps.get
mix ecto.setup
mix phx.server
```

控制平面监听 `http://localhost:4000`；`/portal` 提供已构建的 Solid shell（先运行 `pnpm --filter @symmetry/frontend build`），`/api/v2/*` 暴露 v2 API。

守护进程注册是交互式的：

```sh
cd daemon
go test -race ./...
go run ./cmd/symmetryd enroll --automation
# 打开打印出的验证 URL 并输入 user code
go run ./cmd/symmetryd status
```

`symmetryd` 的单写者 SQLite WAL 状态位于 `$XDG_STATE_HOME/symmetry/v2/state.db`（Windows：`%LOCALAPPDATA%\symmetry\v2\state.db`）。明文 HTTP 控制 URL 仅允许 loopback。90 天 `instance_token` 保存在 OS 凭据存储中（Windows Credential Manager、macOS Keychain 或 Linux Secret Service；无头 CI 只有在设置 `SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1` 时才可使用 `0600` 文件存储）。崩溃后可运行 `symmetryd recover`，针对持久化的 control URL 重放持久回执。

### 生产部署模式

三个 Compose 入口共享同一个控制平面 release 与同一个真实 PostgreSQL 18 引擎：

- **单容器（Solo）**（`compose.solo.yaml`）：一个 `symmetry-solo` 容器内置 PostgreSQL 18，只需一个持久卷，适合单机与小团队。
- **内置 PostgreSQL 18**（`compose.production.yaml` + `compose.bundled.yaml`）：生产容器组合外加 `postgres:18.7-alpine` 服务及其数据卷。
- **外部 PostgreSQL 18**（`compose.production.yaml`）：生产容器通过 `DATABASE_URL` 或拆分 `PG*` 变量连接部署方提供的 PostgreSQL 18。

```sh
# 单容器：一个容器、一个持久卷
cp .env.solo.example .env.solo   # 替换所有占位值
docker compose -f compose.solo.yaml --env-file .env.solo up -d --build
```

`compose.production.yaml` 是完整生产拓扑：固定版本的 Traefik v3 `edge` 是唯一对外服务，在 `${SYMMETRY_HTTP_PORT}` / `${SYMMETRY_HTTPS_PORT}` 上终止 TLS，控制平面保持在私有 Docker 网络中。`SYMMETRY_TLS_MODE` 选择 `custom-cert`、`acme-http`、`acme-dns` 或 `tailscale`；`compose.byo-proxy.yaml` 覆盖文件会停止 Traefik，并把 `control` 绑定到 `127.0.0.1` 供 Caddy、Nginx、Cloudflare Tunnel 或 Envoy 使用。PostgreSQL 18 由部署方通过 `DATABASE_URL` 提供，或由内置覆盖文件启动。

`backend` 网络子网由 `SYMMETRY_BACKEND_SUBNET` 固定，edge 地址与 `SYMMETRY_WEBHOOK_TRUSTED_PROXIES` 因此在重启后保持稳定；`tailscale` 模式通过 `SYMMETRY_TAILSCALE_SOCKET_DIR` 只读挂载宿主机 `tailscaled` 的 socket，容器内不再读取任何 auth key。

```sh
cp .env.production.example .env.production
# 替换所有占位值：DATABASE_URL、PHX_HOST、SECRET_KEY_BASE、
# SYMMETRY_PUBLIC_ORIGIN、ENTRA_*、Cloak 密钥、SYMMETRY_TLS_MODE（custom-cert 还需证书路径）
docker compose -f compose.production.yaml --env-file .env.production config
docker compose -f compose.production.yaml --env-file .env.production up -d --build

# 改为内置 PostgreSQL 18：追加覆盖文件
docker compose -f compose.production.yaml -f compose.bundled.yaml \
  --env-file .env.production up -d --build

# 改用自带反向代理，不启动 Traefik 边缘
docker compose -f compose.production.yaml -f compose.byo-proxy.yaml \
  --env-file .env.production up -d --build
```

`up -d --build` 会从当前检出编译控制平面镜像。将 `SYMMETRY_CONTROL_IMAGE` 设为已发布标签（例如 `ghcr.io/wxxb789/symmetry-control:0.3.0`），并先执行 `docker compose … pull control control-migrate`，即可改为运行发布镜像；随后 `up -d` 不再构建。

迁移容器在控制平面启动前执行 `SymmetryControl.Release.migrate()`。轮换 Cloak 密钥时，把旧主密钥的 id/key 保留在 `SYMMETRY_CLOAK_RETIRED_KEY_IDS` / `SYMMETRY_CLOAK_RETIRED_KEYS`，并为 `SYMMETRY_CLOAK_PRIMARY_KEY_ID` 分配新的独立 id，使既有 `AES.GCM.V1.<id>` 密文保持可解密。可选的 Team Dreaming 定价与 PR review 自动化设置也记录在同一模板中。

### Kubernetes（Helm）

`deploy/helm/symmetry/` 使用标准 Kubernetes API（不含任何厂商 CRD）把已发布的控制平面镜像部署到 AKS、EKS、GKE 或 ACK。密钥始终来自外部管理的 Secret；pre-install/pre-upgrade Job 执行 `SymmetryControl.Release.migrate()`；`livenessProbe` / `readinessProbe` 分别使用 `/healthz/live` 与 `/healthz/ready`。

```sh
helm upgrade --install symmetry deploy/helm/symmetry \
  --namespace symmetry --create-namespace \
  --values deploy/helm/symmetry/examples/values-aks.yaml \
  --timeout 10m
```

Chart 随仓库发布；[Kubernetes（Helm）](docs/runbooks/kubernetes.md) 说明 AKS、EKS、GKE、ACK 覆盖文件、外部 Secret、多副本集群与 Traefik/自带 Ingress。

参见[部署](docs/runbooks/deployment.md)与 [symmetryd 接入](docs/runbooks/symmetryd-onboarding.md)。

## 配置与协议

- **线上契约** —— `contracts/spec/*.tsp` 中的规范 TypeSpec 定义，编译为 OpenAPI 3.1 与 JSON Schema Draft 2020-12，在 Elixir（`jsv`）、Go（`santhosh-tekuri/jsonschema/v6`）与 TypeScript（浏览器 SPA 使用零 `eval` 编译期 `valibot` 校验器，配合共享语料库）中一致校验；校验前由严格 raw-JSON 扫描器拒绝重复成员、非法 UTF-8 与超出 IEEE-754 安全范围的整数。使用 `pnpm contracts:check` 验证。
- **认证** —— 参见[认证](#认证)。
- **运行** —— PostgreSQL 拥有 `execution_requests`、`runs` 与 `leases` 栅栏。终止结算接受 `lease_expires_at + 8 分钟` 内新的、未被取代的转换，对精确 `(run_id, transition_id)` 与规范 body 重放保持幂等，并在重启后借助持久 `instance_token` 恢复。
- **生产防护** —— dev/test 认证绕过模块与路由不存在于 `MIX_ENV=prod` 构建中。

参见[设计决策](docs/design/README.md)、[架构与认证](docs/design/architecture-and-auth.md)与[质量门](docs/design/quality.md)。

## 平台支持

- **控制平面** —— 原生 **Linux**。Windows 或 macOS 请通过 Docker 运行；Kubernetes 使用相同的 Linux 容器镜像。
- **执行守护进程** —— 原生支持 **Linux** 与 **Windows**，并在 CI 中验证。发布归档也包含 **darwin/arm64**，但原生 macOS 守护进程验收尚未完成；在完成前请将 macOS 视为不受支持。不支持 FreeBSD。
- **要求** —— 在 Linux 上，每个受监督的进程树是一个进程组，按数字进程组 ID 发送信号并探测。PID 1 必须回收孤儿进程：容器中请使用 `docker run --init` 或 tini（已发布的 daemon 镜像即如此）。否则被终止的孙进程会保持僵尸状态，守护进程会报告进程树仍在运行。
- **时间** —— 执行机器必须与 NTP 同步。超出租约安全边距的时钟偏差会作为诊断警告报告。

参见[守护进程、Harness 与自动化](docs/design/daemon-harness-and-automation.md)了解自有的进程组/Windows Job 边界。

## 项目状态

> **Symmetry v2 当前版本为 `0.3.0`（标签 `v0.3.0`，继 `v0.2.0` 与 `v0.2.1` 之后），按零人工自动化验证政策验收：Layer 1 检查加上全栈容器 E2E（J1–J6）、solo/Traefik/TLS 容器冒烟、Helm 静态审计与 CI 浏览器测试。真实 Microsoft Entra 租户点击验证未执行，作为已披露的外部环境缺口保留（[Goal 0019](docs/goals/archive/0019-first-release-live-acceptance-and-tag.md)）。**

已在 `main` 上实现并持续验证：

- 持久编排核心：实例、运行时、任务、运行、租约、转换、命令与事件持久化于 PostgreSQL，具备栅栏化领取、工作区隔离、进程树监督、唤醒通知、对账与持久本地发件箱。
- 零密钥 Entra ID 认证、四类凭据、使用时吊销检查与带隔离的预发送清洗。
- Solid 2.0 门户界面：Workroom、Board、Sessions/Dreaming 与 Fleet Console。
- Team Harness Bundle 同步、诚实能力矩阵、Windows Job Object / POSIX 进程组隔离、Workroom、转发与同一工作区智能体切换。
- PostgreSQL 18 FTS 会话归档、recall MCP、Team Dreaming 提议，以及可选的 GDD 与 PR review 自动化。
- TypeSpec / OpenAPI 3.1 / JSON Schema Draft 2020-12 契约，含生成的 TypeScript/Go 绑定、零 `eval` 浏览器校验器、基于仅限属主本地 IPC 的常驻 `symmetryd serve`、一等 GitHub Copilot CLI 支持与三运行时可执行 fixture 语料库。
- 发布打包：跨平台 `symmetryd` 归档、`SHA256SUMS`、GHCR 镜像、CI Docker 构建与 PostgreSQL 18 全栈 release smoke。

下一阶段记录在[目标](docs/goals/README.md)；历史目标位于 [`docs/goals/archive/`](docs/goals/archive/)。

## 仓库结构

```text
symmetry/
├── control/                 # Elixir/Phoenix 控制平面
│   └── lib/symmetry_control_web/   # HTTP API、channels、portal 控制器
├── daemon/                  # Go 执行守护进程（symmetryd）
│   └── internal/harness/    # 原生编码智能体适配器
├── contracts/               # JSON Schema 源码 + 生成的 TS/Go 类型
├── frontend/                # Solid 2.0 门户
├── docs/                    # 设计、目标、runbook、证据
├── docker/                  # 容器构建与 Traefik v3 边缘配置
├── deploy/helm/symmetry/    # 云中立控制平面 Helm chart 与各云 values 覆盖
├── .harness/                # 门禁入口、按工具链划分的检查组、自测试
├── scripts/                 # 产品资产生成器（SEO/社交素材）
├── compose.yaml             # 可信本地开发栈
├── compose.production.yaml  # Traefik v3 TLS 边缘生产拓扑
├── compose.byo-proxy.yaml   # 覆盖文件：自带反向代理、control 仅绑定回环
├── .env.production.example  # 生产环境变量模板
└── CHANGELOG.md
```

## 文档

`docs/runbooks/` 是当前运维文档，`docs/design/` 是规范设计，`docs/goals/archive/` 保存已归档契约。`docs/protocol-v1.md` 是已退役 v1 协议的历史证据。1.0 之前不提供任何兼容或数据迁移路径（[ADR-0006](docs/adr/0006-pre-1-0-no-compatibility.md)）。`docs/evidence/` 仅对其自身日期、Subject 与证明范围有效；`docs/TODO.md` 只保存未完成或进行中的工作，已完成条目移入 `docs/archive/CLOSED-TODO.md`。

| 文档 | 内容 |
| --- | --- |
| [设计决策](docs/design/README.md) | 固定核心架构与边界 |
| [架构与认证](docs/design/architecture-and-auth.md) | 拓扑、PostgreSQL 18 schema、Entra PKCE/device 认证与凭据类别 |
| [会话、记忆与 Dreaming](docs/design/sessions-memory-dreaming.md) | 归档 FTS、隔离、recall MCP 与 Dreaming 声明 |
| [守护进程、Harness 与自动化](docs/design/daemon-harness-and-automation.md) | 探测、Harness 同步、GDD 授权与 PR review 隔离 |
| [质量门](docs/design/quality.md) | 必需检查、不变量与证据规则 |
| [部署](docs/runbooks/deployment.md) | Entra 应用注册、生产 Compose、TLS 与重新部署 |
| [Kubernetes（Helm）](docs/runbooks/kubernetes.md) | AKS、EKS、GKE、ACK 安装、外部 Secret、迁移 Job、探针、多副本与 Traefik/自带 Ingress |
| [symmetryd 接入](docs/runbooks/symmetryd-onboarding.md) | 安装、校验、注册、serve 与恢复 |
| [Runbook 索引](docs/runbooks/README.md) | 全部运维流程与可选验证方法 |
| [CHANGELOG](CHANGELOG.md) | 首个发布所需的 v2 基线 |

## 贡献

本项目遵循 [`AGENTS.md`](AGENTS.md) 中的贡献者契约：具有完整行为契约的有界变更、保留栅栏与幂等性、以及证据绑定的验证。编辑前请阅读适用的 `AGENTS.md` 与设计文档，并运行变更风险面所需的检查。缺失的检查仍然是缺失的——绝不可假定其通过。

## 许可证

基于 [MIT 许可证](LICENSE) 发布。

Copyright (c) 2026 Symmetry contributors.
