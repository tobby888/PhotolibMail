# PhotolibMail

PhotolibMail 是 PhotoLib 生态的统一邮件发信、多发信服务商调度、公共模板中心与自定义消息群发服务。

- **技术栈**：Go 1.26 + Svelte 5 + Vite 8 + MySQL 8，前端编译产物直接嵌入单一可执行文件（`CGO_ENABLED=0`）。
- **零冗余权限系统**：登录鉴权与角色权限完全委托给 [PhotolibIdp](https://github.com/tobby888/PhotolibIdp)（`mail.compose` / `mail.templates` / `mail.admin`，系统管理员默认拥有全部权限）。
- **动态多发信服务商**：支持在控制台动态增删改最多 20 个 SMTP 服务商、拖拽/上下调整优先级顺序、AES-256-GCM 密码加密、`from_address` 与登录名分离、默认 `Reply-To` / `Cc`、单服务商每分钟限频与自动顺延（Failover），并支持 `.env` 兜底。
- **全生态模板中心**：统一托管公共邮件版式（`SHARED_LAYOUT`）及 PhotoLib（工时申报/审核通过/清算单/统计导出）、Deplyt（部署成功/版本切换成功）、自定义消息的全部模板；业务方发信时只需传 `templateCode` + 变量即可自动套用当前生效模板与 PhotoLib 品牌图标。
- **自定义消息发信**：管理员与获授权的部长可直接从 PhotolibIdp 成员通讯录勾选收件人或输入外部邮箱，预览并逐人独立群发自定义邮件，实时查看进度与失败重发。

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

---

## MySQL 表说明

PhotolibMail 启动时自动执行 `CREATE TABLE IF NOT EXISTS`，全部表统一使用 `pmail_*` 前缀，**既可部署在新建的独立数据库（推荐 `photolib_mail`），也可安全复用与 PhotoLib 同一 MySQL 实例**：

- `pmail_provider`：多发信服务商（SMTP）配置、顺序与健康状态
- `pmail_template`：公共版式与各业务模板自定义版本（乐观锁）
- `pmail_client`：PhotoLib / Deplyt 等接入应用的 API Token（SHA-256 哈希存储）
- `pmail_batch`：自定义消息群发批次汇总
- `pmail_message`：统一发信流水、异步队列、幂等键与重试状态

---

## 生产部署（systemd + 同机 Nginx）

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

### 2. Nginx 反向代理示范

业务服务（PhotoLib、Deplyt）同机直接访问 `http://127.0.0.1:8092`，无需绕公网；仅控制台通过 Nginx 暴露 HTTPS：

```nginx
server {
    listen 443 ssl http2;
    listen [::]:443 ssl http2;
    server_name mail.example.com;

    ssl_certificate     /etc/nginx/ssl/mail.example.com.pem;
    ssl_certificate_key /etc/nginx/ssl/mail.example.com.key;
    ssl_protocols       TLSv1.2 TLSv1.3;

    client_max_body_size 10m;

    location = /healthz {
        access_log off;
        proxy_pass http://127.0.0.1:8092;
    }

    location = /auth/callback {
        access_log off;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_pass http://127.0.0.1:8092;
    }

    location / {
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout 120s;
        proxy_pass http://127.0.0.1:8092;
    }
}
```

---

## 统一发信 API 契约

业务服务使用 `Authorization: Bearer <token>`（在控制台「接入应用」签发）调用：

- `GET /api/v1/send/status`：查询发信通道配置状态与首选发件地址。
- `POST /api/v1/send`：统一发信入口，支持：
  - `mode`: `"sync"`（立即投递并返回结果）或 `"async"`（入队异步投递并指数退避重试）
  - `idempotencyKey`: 可选幂等键，防止网络重试导致重复发信
  - `templateCode` + `variables`: **推荐模式**，自动套用公共版式、校验必填变量、内嵌 PhotoLib 品牌图标并发送
  - 直发模式（`subject` + `html` / `plainText` + 可选 `wrapLayout` / `inlineImages`）
- `GET /api/v1/templates/{code}`：获取当前生效的模板与公共版式。
- `POST /api/v1/templates/{code}/render`：仅按指定模板渲染 HTML / 纯文本（支持 `EMAIL` / `PREVIEW` / `INBOX`），供 PhotoLib 预览、导出 PDF 与写入站内信快照复用。
