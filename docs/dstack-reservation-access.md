# dstack 预约模型访问控制

dstack-portal 在 GPU 预约（`kind: deploy`）就绪后主动通知 new-api：只有当前预约用户可以使用对应模型。
new-api 不轮询 dstack，也不修改用户 token 的 `ModelLimits`；授权保存在独立表中，token 本身保持不变。

## 数据流

```
dstack-portal scheduler
  └─ 同一 SQLite 事务写 outbox
       └─ sender 重试 POST /api/internal/dstack/events
            └─ new-api: dstack_runs / dstack_grants / channel
用户 ── sk-... ──> new-api /v1/chat/completions
                     └─ Distribute: 有 grant 才放行，并只路由到该 grant 的 run channel
```

## 事件接口

`POST /api/internal/dstack/events`

鉴权：`Authorization: Bearer <robot admin 的 access_token>`，不走 OIDC。
路由要求 `AdminAuth + ChannelSensitiveWrite`。

```json
{
  "batchId": "uuid",
  "events": [
    {
      "eventId": "uuid",
      "type": "run.online",
      "revision": 1,
      "run": {
        "runName": "deepseek-flash-1203-s1-8g-b26",
        "model": "deepseek-flash",
        "endpoint": "http://deepseek-flash-1203-s1-8g-b26-http.dstack.svc.cluster.local:8000",
        "apiKey": "sk-...",
        "expiresAt": 1764770400
      }
    },
    {
      "eventId": "uuid",
      "type": "grant",
      "revision": 1,
      "runName": "deepseek-flash-1203-s1-8g-b26",
      "model": "deepseek-flash",
      "email": "alice@neospark-ai.com",
      "slotId": 123,
      "expiresAt": 1764770400
    },
    {
      "eventId": "uuid",
      "type": "revoke",
      "revision": 2,
      "slotId": 123
    },
    {
      "eventId": "uuid",
      "type": "run.offline",
      "revision": 2,
      "runName": "deepseek-flash-1203-s1-8g-b26"
    }
  ]
}
```

| 事件 | 字段 | 行为 |
| --- | --- | --- |
| `run.online` | `run.runName/model/endpoint/apiKey/expiresAt` | 按 `dstack-<runName>` 创建/更新 channel（tag `dstack-reservation`），启用渠道 |
| `grant` | `email/model/runName/slotId/expiresAt` | `slotId` 为键写入授权；同一共享 run 的多个用户就是多条 grant |
| `revoke` | `slotId` | 删除该 slot 的授权；`expiresAt` 到期也会自动失效 |
| `run.offline` | `runName` | 禁用对应 channel；run 被后续预约接力时不要发此事件 |

响应：

```json
{
  "success": true,
  "data": [
    {"eventId": "uuid", "status": "applied"},
    {"eventId": "uuid", "status": "duplicate"},
    {"eventId": "uuid", "status": "ignored"},
    {"eventId": "uuid", "status": "rejected", "error": "..."}
  ]
}
```

- `eventId` 必须全局唯一（建议 UUID），重放安全。
- `revision` 按 `slotId` / `runName` 单调递增；旧 revision 直接 `ignored`，防止乱序把过期授权复活。
- `grant.expiresAt <= now` 直接 `ignored`；即使 `revoke` 丢失，到期后也会 403。
- HTTP 5xx / 网络错误应重试整批；`rejected` 表示事件本身非法，记录日志后不要无限重试。
- 单批最多 1000 条。

## 门控行为

- `DSTACK_GATE_MODE=off`：只建渠道/存授权，不做访问控制（灰度用）。
- `DSTACK_GATE_MODE=shadow`：没有授权的请求只记日志，不拒绝。
- `DSTACK_GATE_MODE=enforce`：
  - `Distribute` 检查 `(email, model, 有效 grant)`；无 grant 返回 403 `model_reservation_required`。
  - 有 grant 时只允许路由到该 grant 的 `runName` 对应 channel；retry/affinity 都不会跑到别人或公共渠道。
  - `/v1/models` 隐藏没有有效授权的 dstack 模型。
  - admin/root 默认绕过（`DSTACK_BYPASS_ADMIN=true`）。
- token 自己的 `ModelLimits` 仍然生效：grant 是"允许"，白名单是"再收窄"。

## 配置

| 环境变量 | 默认 | 说明 |
| --- | --- | --- |
| `DSTACK_GATE_MODE` | `off` | `off` / `shadow` / `enforce` |
| `DSTACK_BYPASS_ADMIN` | `true` | 管理员是否绕过预约门控 |
| `DSTACK_CHANNEL_GROUP` | `default` | 自动创建的渠道所属 group |

## robot admin 账户要求

在 new-api 创建一个专用账号，供 dstack-portal 调用内部接口：

1. 用户名 `robot-dstack`（唯一，≤20 字符），邮箱 `robot-dstack@neospark-ai.com`（审计用），角色 **admin**（不要 root），状态 enabled。
2. 只授予需要的权限（root 通过 `PUT /api/user` 的 `admin_permissions`，或在权限编辑器中设置）：

   ```json
   {
     "admin_permissions": {
       "channel": {
         "read": true,
         "operate": true,
         "write": true,
         "sensitive_write": true
       }
     }
   }
   ```

   `sensitive_write` 覆盖创建渠道、更新 key/base_url；`read` 用于 `/status`。
3. 以 robot 账号登录后生成 PAT（`GET /api/user/token`，或后台「生成访问令牌」），只显示一次。
4. 把 PAT 放进 dstack-portal 可读的 Secret（例如 `neospark/dstack-portal` 的 `new-api-robot-token`），dstack 用它作为 `Authorization: Bearer ...`。
5. PAT 轮换：重新生成后更新 Secret 并重启 dstack sender；旧 PAT 立即失效。
6. 不需要给 robot 建 Key、不需要 OIDC、不需要给它分配模型额度。

网络边界：只允许 dstack-portal pod 访问 `new-api:4004`；该接口没有走 Traefik，PAT 是唯一的鉴权边界。

## dstack 侧发送建议

- 在 slot 状态变成 `running + notified=1` 时写 outbox：`run.online`（如果该 run 首次上线）+ `grant`。
- 时段结束/`stopped`/`failed`/`cancelled` 时写 `revoke`；run 被删除/确认下线时写 `run.offline`。
- 共享 run 上每个当前时段用户各一条 `grant`；接力 run 不发 `run.offline`。
- sender 指数退避重试，同一批按顺序发送；定期（如每 5 分钟）重发当前所有 `run.online + grant` 作为幂等补偿，`revoke` 丢失由 `expiresAt` 兜底。

## 已知限制

- 自动创建的渠道固定落在 `DSTACK_CHANNEL_GROUP`（默认 `default`）；token 使用其它 group 时不会路由到这些模型。
- dstack 模型名不要和现有公共渠道重名，否则门控会同时影响公共模型。
- 只覆盖 `kind: deploy` 预设；用户在 dev 环境手动起的 vLLM/sglang 不在范围内。
- 模型必须提供 `apiKey`（当前三个 deploy 预设都有）；空 key 会被 `run.online` 拒绝。
- 管理员绕过门控；如需完全严格，把 `DSTACK_BYPASS_ADMIN=false`。