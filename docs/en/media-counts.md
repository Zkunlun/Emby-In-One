# Media library counts API

[Project home](../../README_EN.md) · [Documentation](README.md) · [简体中文](../media-counts.md)

Applies to the V1.4.25 source line (consult GitHub Releases for formal publication).

> Starting with V1.4.25, `/Items/Counts` is a **live, uncached concurrent aggregation** endpoint (the legacy in-memory cache, background polling scheduler, and strict query allowlist were removed), aligning with EIO's no-cache architecture.

Authenticated clients call `GET /Items/Counts` (also `/emby/Items/Counts`; `HEAD` is supported with the same route and headers).

## Scope and Fields

- **Authorization & liveness**: Queries only authorized, online upstreams with `aggregationDisabled` unset. If no eligible upstream exists, returns `200` with zeroed core counts.
- **Required core fields**: `MovieCount`, `SeriesCount`, `EpisodeCount`. Upstreams missing or returning invalid values for any core field are treated as failed for that request and skipped.
- **Optional official fields**: `AlbumCount`, `ArtistCount`, `BookCount`, `BoxSetCount`, `GameCount`, `GameSystemCount`, `ItemCount`, `MusicVideoCount`, `ProgramCount`, `SongCount`, `TrailerCount`. An optional field is included **only when every successful upstream returned a valid nonnegative integer for it** (absent sources are never fabricated as `0`). Malformed optional fields do not invalidate the core three counts.
- **Aggregation**: Sums per-source counts without cross-source deduplication, using `*big.Int` to prevent `int64` overflow across sources.
- **Timeouts & cancellation**: Concurrent fan-out bounded by `timeouts.global` and the incoming request context. Client cancellation returns cleanly without emitting a spurious `502`.

## Query Parameters and Auth Boundaries

- `UserId` (case-insensitive): May be omitted, empty, or match the current local user / legacy alias. Specifying another user or a raw upstream user ID returns `403`.
- Client metadata parameters (such as `X-Emby-Language`, `X-Emby-Client*`, `X-Emby-Device-*`) and extra query parameters are no longer rejected with `400`. Outbound upstream requests construct a clean query string and never forward raw client parameters or the local `ProxyToken`.
- Authorization is rechecked after upstream fan-out completes; if the token was revoked or the user was disabled mid-flight, the handler returns `401`.
- Responses set `Cache-Control: private, no-store`.

| Condition | Client result |
| --- | --- |
| At least one authorized online upstream succeeds | `200` with core 3 counts + shared valid optional fields |
| No authorized / online / aggregation-enabled upstreams | `200` with `{"MovieCount":0,"SeriesCount":0,"EpisodeCount":0}` |
| All authorized online upstreams fail | `502` |
| Unauthenticated, invalid token, or mid-flight revocation | `401` |
| `UserId` targets another user or a raw upstream user ID | `403` |
