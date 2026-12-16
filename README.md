# PhotolibMail

PhotolibMail 是 PhotoLib 生态的统一邮件发信、多发信服务商调度、公共模板中心与自定义消息群发服务。

- **技术栈**：Go 1.26 + Svelte 5 + Vite 8 + MySQL 8，前端编译产物直接嵌入单一可执行文件（`CGO_ENABLED=0`）。
- **零冗余权限系统**：登录鉴权与角色权限完全委托给 [PhotolibIdp](https://github.com/tobby888/PhotolibIdp)（`mail.compose` / `mail.templates` / `mail.admin`，系统管理员默认拥有全部权限）。
- **动态多发信服务商**：支持在控制台动态增删改最多 20 个 SMTP 服务商、拖拽/上下调整优先级顺序、AES-256-GCM 密码加密、`from_address` 与登录名分离、默认 `Reply-To` / `Cc`、单服务商每分钟限频与自动顺延（Failover），并支持 `.env` 兜底。
- **全生态模板中心**：统一托管公共邮件版式（`SHARED_LAYOUT`）及 PhotoLib（工时申报/审核通过/清算单/统计导出）、Deplyt（部署成功/版本切换成功）、PhotolibIdp（注册邮箱验证码/找回密码链接）、自定义消息的全部模板；业务方发信时只需传 `templateCode` + 变量即可自动套用当前生效模板与 PhotoLib 品牌图标。
- **自定义消息发信（富文本 + OSS 限时附件）**：管理员与获授权的部长可通过四种方式添加收件人：勾选 PhotolibIdp 成员、从个人通讯录选择、导入 Excel/CSV（自动识别「姓名」「邮箱」列）或手动输入外部邮箱，并可在发送前逐个编辑、移除已选收件人；每位用户拥有仅自己可见的通讯录，支持手动添加与 Excel 批量导入。撰写中的邮件可随时保存为草稿（Ctrl+S），草稿内容以 JSON 形式存放在阿里云私有 OSS（`<附件前缀>/drafts/`），MySQL 仅保存索引，发送成功后自动删除对应草稿。使用可视化富文本编辑器排版正文（带服务端 XSS 清洗）、上传文件/图片到阿里云私有 OSS 并签发带有效期的下载链接（有效期与单文件上限由管理员统一管控），预览并逐人独立群发自定义邮件，实时查看进度与失败重发。
- **服务端定时发送**：撰写自定义邮件时可勾选「定时发送」并选择北京时间（最多提前 30 天）。邮件在提交时即渲染并写入 MySQL 队列（`PENDING` + `next_attempt_at = scheduled_at`），到点由服务端后台 worker 自动投递，不依赖浏览器或客户端在线，服务重启后仍会继续发送（停机期间到点的邮件在启动后立即补发）。发送前可在「批次记录」中整批取消，或在发信流水中逐封取消；带 OSS 附件的定时邮件，其下载链接有效期从计划发送时间起算。

---

## 本地构建与测试

需 Go 1.26 与 Node 22+：

```sh
npm --prefix frontend ci
npm --prefix frontend run build
go test -race ./...
go vet ./...
CGO_ENABLED=0 go build -trimpath -o photolib-mail .
```

定时发送的 MySQL 集成测试默认跳过，需指向一个可清空的测试库才会运行（会删除并重建其中的 `pmail_batch` / `pmail_message` 表）：

```sh
PMAIL_TEST_MYSQL_DSN='user:pass@tcp(127.0.0.1:3306)/pmail_test?parseTime=true&loc=Asia%2FShanghai' go test -run MySQL ./...
```

---

## MySQL 表说明

PhotolibMail 启动时自动执行 `CREATE TABLE IF NOT EXISTS`，全部表统一使用 `pmail_*` 前缀，**既可部署在新建的独立数据库（推荐 `photolib_mail`），也可安全复用与 PhotoLib 同一 MySQL 实例**：

- `pmail_provider`：多发信服务商（SMTP）配置、顺序与健康状态
- `pmail_template`：公共版式与各业务模板自定义版本（乐观锁）
- `pmail_client`：PhotoLib / Deplyt 等接入应用的 API Token（SHA-256 哈希存储）
- `pmail_batch`：自定义消息群发批次汇总（含定时发送时间 `scheduled_at` 与已取消数量）
- `pmail_message`：统一发信流水、异步/定时队列、幂等键与重试状态

> 升级说明：旧版本数据库会在启动时自动补齐 `pmail_batch.scheduled_at`、`pmail_batch.canceled_count`、`pmail_message.scheduled_at` 三列，无需手动迁移。
- `pmail_setting`：管理员配置的 OSS 附件链接有效期与单文件上传上限
- `pmail_attachment`：上传到阿里云 OSS 的文件元数据、SHA-256 与最近签发的链接过期时间

---

## 生产部署（systemd + 同机 Caddy）

```sh
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin photolib-mail
sudo install -d -m 0755 /opt/photolib-mail
sudo install -m 0755 photolib-mail /opt/photolib-mail/photolib-mail
sudo install -o root -g photolib-mail -m 0640 .env.example /opt/photolib-mail/.env
sudoedit /opt/photolib-mail/.env
sudo install -m 0644 photolib-mail.service /etc/systemd/system/photolib-mail.service
sudo systemctl daemon-reload
sudo systemctl enable --now photolib-mail
curl -fsS http://127.0.0.1:8092/healthz
```

### 1. 在 PhotolibIdp 注册 PhotolibMail 并分配权限

1. 进入 PhotolibIdp「应用注册与权限管理」→ 新建应用：
   - 应用名称：`PhotolibMail`
   - Client ID：`photolib-mail`
   - 回调 URL：`https://mail.example.com/auth/callback`
   - 访问准入策略：`RESTRICTED`，点击「填入 PhotolibMail 推荐权限」：
     - `mail.compose`：自定义消息发信（授予部长与管理员）
     - `mail.templates`：邮件模板与版式编辑
     - `mail.admin`：发信服务商、接入应用与全部发信流水管理
   - 勾选允许登录的部长账号并为其分配 `mail.compose` 权限（系统管理员自动拥有全部权限）。
2. 将 `IDP_CLIENT_ID` 与 `IDP_CLIENT_SECRET` 写入 `/opt/photolib-mail/.env`。

### 2. 为 PhotolibIdp 签发发信令牌（注册验证码与找回密码）

PhotolibIdp 通过本服务发送注册邮箱验证码（`idp.register.verification`）与找回密码链接（`idp.password.reset`）：

1. 在控制台「接入应用」点击「快速添加 PhotolibIdp」（应用标识 `photolib-idp`，允许模板 `idp.*`），复制签发的 API Token。
2. 写入 PhotolibIdp 的 `.env`：`IDP_MAIL_URL=http://127.0.0.1:8092`、`IDP_MAIL_TOKEN='签发的令牌'`。

PhotolibIdp 以同步模式并携带 `storeContent: false` 调用，发信流水只记录收件人、主题与状态，验证码与重置链接不落库（这类邮件在流水中也无法「重发」，需由用户在认证中心重新获取）。

### 3. Caddy 反向代理示范

业务服务（PhotoLib、Deplyt）同机直接访问 `http://127.0.0.1:8092`，无需绕公网；仅控制台通过 Caddy 暴露 HTTPS（自动签发与续期证书）：

```caddyfile
mail.example.com {
    encode zstd gzip

    request_body {
        max_size 210MB
    }

    reverse_proxy 127.0.0.1:8092 {
        header_up X-Real-IP {remote_host}
        transport http {
            response_header_timeout 300s
        }
    }
}
```

配置完成后校验并热重载 Caddy：

```sh
sudo caddy validate --config /etc/caddy/Caddyfile
sudo systemctl reload caddy
```

---

## 统一发信 API 契约

业务服务使用 `Authorization: Bearer <token>`（在控制台「接入应用」签发）调用：

- `GET /api/v1/send/status`：查询发信通道配置状态与首选发件地址。
- `POST /api/v1/send`：统一发信入口，支持：
  - `mode`: `"sync"`（立即投递并返回结果）或 `"async"`（入队异步投递并指数退避重试）
  - `scheduledAt`: 可选定时发送时间（RFC 3339，如 `2026-01-02T09:00:00+08:00`；不带时区时按北京时间解析），最多提前 30 天。传入后默认按 `async` 处理（与 `mode: "sync"` 同时使用会返回 400）；已到期或过去的时间视为立即发送。响应中返回 `scheduledAt`。
  - `idempotencyKey`: 可选幂等键，防止网络重试导致重复发信
  - `templateCode` + `variables`: **推荐模式**，自动套用公共版式、校验必填变量、内嵌 PhotoLib 品牌图标并发送
  - 直发模式（`subject` + `html` / `plainText` + 可选 `wrapLayout` / `inlineImages`）
- `GET /api/v1/send/{id}`：查询本应用发出的某封邮件的状态（`PENDING` / `SENDING` / `SENT` / `FAILED` / `CANCELED`、`scheduledAt`、`sentAt` 等）。
- `POST /api/v1/send/{id}/cancel`：取消本应用尚未开始投递（`PENDING`）的邮件，常用于撤回定时邮件；已在投递或已完成时返回 409。
- `GET /api/v1/templates/{code}`：获取当前生效的模板与公共版式。
- `POST /api/v1/templates/{code}/render`：仅按指定模板渲染 HTML / 纯文本（支持 `EMAIL` / `PREVIEW` / `INBOX`），供 PhotoLib 预览、导出 PDF 与写入站内信快照复用。
