# 模型预约访问控制

外部预约调度器在模型实例就绪后主动通知 new-api：只有当前预约用户可以使用对应模型。
new-api 不轮询调度器，也不修改用户 token 的 `ModelLimits`；授权保存在独立表中，token 本身保持不变。

该接口与具体调度器无关，任何能按本文事件契约推送状态的预约系统都可以接入。

## 数据流

```
外部预约调度器
  └─ 同一事务写 outbox
       └─ sender 重试 POST /api/internal/model-reservations/events
            └─ new-api: reservation_instances / reservation_grants / channel
用户 ── sk-... ──> new-api /v1/chat/completions
                     └─ Distribute: 有 grant 才放行，并只路由到该 grant 的 instance channel
```

## 事件接口

`POST /api/internal/model-reservations/events`

鉴权：`Authorization: Bearer <robot admin 的 access_token>`，不走 OIDC。
路由要求 `AdminAuth + ChannelSensitiveWrite`。

```json
{
  "batchId": "uuid",
  "events": [
    {
      "eventId": "uuid",
      "type": "instance.online",
      "revision": 1,
      "instance": {
        "instanceId": "deepseek-flash-1203-s1-8g-b26",
        "model": "deepseek-flash",
        "endpoint": "http://deepseek-flash-1203-s1-8g-b26-http.reservation.svc.cluster.local:8000",
        "apiKey": "sk-...",
        "expiresAt": 1764770400
      }
    },
    {
      "eventId": "uuid",
      "type": "grant",
      "revision": 1,
      "instanceId": "deepseek-flash-1203-s1-8g-b26",
      "model": "deepseek-flash",
      "email": "alice@neospark-ai.com",
      "reservationId": 123,
      "expiresAt": 1764770400
    },
    {
      "eventId": "uuid",
      "type": "revoke",
      "revision": 2,
      "reservationId": 123
    },
    {
      "eventId": "uuid",
      "type": "instance.offline",
      "revision": 2,
      "instanceId": "deepseek-flash-1203-s1-8g-b26"
    }
  ]
}
```

| 事件 | 字段 | 行为 |
| --- | --- | --- |
| `instance.online` | `instance.instanceId/model/endpoint/apiKey/expiresAt` | 按 `reservation-<instanceId>` 创建/更新 channel（tag `model-reservation`），启用渠道 |
| `grant` | `email/model/instanceId/reservationId/expiresAt` | `reservationId` 为键写入授权；同一共享实例的多个用户就是多条 grant |
| `revoke` | `reservationId` | 删除该预约的授权；`expiresAt` 到期也会自动失效 |
| `instance.offline` | `instanceId` | 禁用对应 channel；实例被后续预约接力时不要发此事件 |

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
- `revision` 按 `reservationId` / `instanceId` 单调递增；旧 revision 直接 `ignored`，防止乱序把过期授权复活。
- `grant.expiresAt <= now` 视为已失效：不创建授权，并清除同一 `reservationId` 的旧授权，`revision` 仍会推进；即使 `revoke` 丢失，到期后也会 403。
- HTTP 5xx / 网络错误应重试整批；`rejected` 表示事件本身非法，记录日志后不要无限重试。
- 单批最多 1000 条。

## 门控行为

- `MODEL_RESERVATION_GATE_MODE=off`：只建渠道/存授权，不做访问控制（灰度用）。
- `MODEL_RESERVATION_GATE_MODE=shadow`：没有授权的请求只记日志，不拒绝。
- `MODEL_RESERVATION_GATE_MODE=enforce`：
  - `Distribute` 检查 `(email, model, 有效 grant)`；无 grant 返回 403 `model_reservation_required`。
  - 有 grant 时只允许路由到该 grant 的 `instanceId` 对应 channel；retry/affinity 都不会跑到别人或公共渠道。
  - `/v1/models` 隐藏没有有效授权的预约模型。
  - admin/root 默认绕过（`MODEL_RESERVATION_BYPASS_ADMIN=true`）。
- token 自己的 `ModelLimits` 仍然生效：grant 是“允许”，白名单是“再收窄”。

## 配置

| 环境变量 | 默认 | 说明 |
| --- | --- | --- |
| `MODEL_RESERVATION_GATE_MODE` | `off` | `off` / `shadow` / `enforce` |
| `MODEL_RESERVATION_BYPASS_ADMIN` | `true` | 管理员是否绕过预约门控 |
| `MODEL_RESERVATION_CHANNEL_GROUP` | `default` | 自动创建的渠道所属 group |

## robot admin 账户要求

在 new-api 创建一个专用账号，供外部预约调度器调用内部接口：

1. 用户名 `robot-reservation`（唯一，≤20 字符），邮箱 `robot-reservation@neospark-ai.com`（审计用），角色 **admin**（不要 root），状态 enabled。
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
4. 把 PAT 放进预约调度器可读的 Secret（例如 `neospark/reservation-scheduler` 的 `new-api-robot-token`），调用方用它作为 `Authorization: Bearer ...`。
5. PAT 轮换：重新生成后更新 Secret 并重启 sender；旧 PAT 立即失效。
6. 不需要给 robot 建 Key、不需要 OIDC、不需要给它分配模型额度。

网络边界：只允许预约调度器 pod 访问 `new-api:4004`；该接口没有走 Traefik，PAT 是唯一的鉴权边界。

## 调度器侧发送建议

- 在预约实例就绪（模型健康检查通过）时写 outbox：`instance.online`（如果该实例首次上线）+ `grant`。
- 预约结束/停止/失败时写 `revoke`；实例被删除/确认下线时写 `instance.offline`。
- 共享实例上每个当前时段用户各一条 `grant`；接力实例不发 `instance.offline`。
- sender 指数退避重试，同一批按顺序发送；定期（如每 5 分钟）重发当前所有 `instance.online + grant` 作为幂等补偿，`revoke` 丢失由 `expiresAt` 兜底。

## 已知限制

- 自动创建的渠道固定落在 `MODEL_RESERVATION_CHANNEL_GROUP`（默认 `default`）；token 使用其它 group 时不会路由到这些模型。
- 预约模型名不要和现有公共渠道重名，否则门控会同时影响公共渠道。
- 只覆盖显式登记为预约实例的模型；用户在开发环境里手动起的推理服务不在范围内。
- 模型必须提供 `apiKey`；空 key 会被 `instance.online` 以 `rejected` 拒绝，且不会阻塞同批后续事件。
- 管理员绕过门控；如需完全严格，把 `MODEL_RESERVATION_BYPASS_ADMIN=false`。
- 多节点部署时，授权快照按 `SYNC_FREQUENCY`（默认 60 秒）从数据库重载，事件只需投递到任意一个节点；其它节点的生效延迟不超过该周期。
- 锁定原任务渠道的提交（如 `/v1/videos/:id/remix`）同样校验 grant，且锁定的渠道必须属于该 grant 的实例。
- 事件按批顺序应用；单条事件以 `eventId` 幂等，`revision` 在读改写事务内推进，跨节点重试不会回退已撤销的授权。
