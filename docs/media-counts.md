# 媒体库统计接口 / Media library counts API

[项目主页](../README.md) · [文档索引](README.md) · [English](en/media-counts.md)

适用主线：V1.4.25（正式版以 GitHub Releases 为准）。

> 自 V1.4.25 起，`/Items/Counts` 已重构为**无缓存实时并发汇总**（移除旧版内存缓存、后台定时轮询 worker 与严格 query 参数白名单），与 EIO「无缓存实时代理」架构保持一致。

客户端通过已认证的 `GET /Items/Counts`（兼容 `/emby/Items/Counts`，同时支持 `HEAD`）读取媒体库统计。

## 汇总范围与字段规则

- **权限与在线过滤**：仅汇总当前用户有权访问、在线且未禁用聚合（`aggregationDisabled != true`）的上游节点；无可用上游时返回 `200` 且核心三字段均为 `0`。
- **核心字段**：`MovieCount`、`SeriesCount`、`EpisodeCount`（均要求上游返回合法非负整数，缺失或非法的上游本轮视为失败并跳过）。
- **可选官方字段**：`AlbumCount`、`ArtistCount`、`BookCount`、`BoxSetCount`、`GameCount`、`GameSystemCount`、`ItemCount`、`MusicVideoCount`、`ProgramCount`、`SongCount`、`TrailerCount`。**仅当所有成功响应的在线上游均提供合法非负整数值时才累加返回**，不会为缺失来源伪造 `0`；某来源的可选字段异常不会使核心三字段失效。
- **求和方式**：逐源直接累加，不做跨源去重；使用大整数（`*big.Int`）累加防止多上游求和溢出。
- **超时与并发控制**：按 `timeouts.global`（及客户端请求上下文）并发向各上游发起 `GET /Items/Counts`；客户端主动断开时不返回虚假 `502`。

## 查询参数与鉴权边界

- `UserId`（大小写不敏感）：可省略、为空或指向当前本地用户 / 兼容旧别名；若指定其他用户或上游真实 UserId，返回 `403`。
- 客户端元数据参数（如 `X-Emby-Language`、`X-Emby-Client*`、`X-Emby-Device-*`）及其他附加参数不再因硬白名单返回 `400`；向每个上游转发时仅构造干净的查询参数（不透传客户端原始参数与本地 `ProxyToken`）。
- 并发请求完成后会二次校验当前请求鉴权状态；若飞行中 Token 被吊销或用户被禁用，返回 `401`。
- 所有成功与失败响应均带 `Cache-Control: private, no-store`。

| 场景 | 返回结果 |
| --- | --- |
| 至少一个有权在线上游成功响应 | `200`，核心 3 字段 + 所有成功上游共有的可选字段 |
| 无授权 / 无在线 / 全部禁用聚合上游 | `200`，`{"MovieCount":0,"SeriesCount":0,"EpisodeCount":0}` |
| 有权在线上游全部失败 | `502` |
| 未认证、Token 失效、飞行中撤权 | `401` |
| `UserId` 指向其他用户或上游真实 UserId | `403` |

## English summary

Read the [full English documentation](en/media-counts.md) for complete instructions, behavior and limits.
