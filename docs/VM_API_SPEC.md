# scrim-tracker Server Integration API Specification

**English** | [日本語](VM_API_SPEC.ja.md)

This document defines the HTTP integration contract between the player-side Go tray agent (`scrim-tracker`) and a team analytics server that ingests post-match data.

---

## 1. End-to-End Flow

1. A player issues a **personal setup code** from the team server's web UI.
2. The player pastes that single-line setup code (`vsa1_...`) into `scrim-tracker` on first launch.
3. `scrim-tracker` verifies connectivity and account linkage via `GET /api/client-matches/ping`, then persists the configuration locally.
4. From then on, the agent stays resident in the background, detects custom match completion, and fetches the post-match detail JSON.
5. The raw JSON is atomically saved locally and uploaded (gzip-compressed) via `POST /api/client-matches`.
6. If the server is temporarily down or unreachable, the match stays in a persistent local queue and retries automatically with exponential backoff.
7. Multiple teammates may run the agent simultaneously; duplicate submissions are deduplicated idempotently on the server by `matchId` (and any server-side fingerprint).

---

## 2. Setup Code Format

To avoid asking players to enter URLs and tokens separately, both are packed into a single string:

```text
vsa1_<base64url_no_padding(JSON)>
```

JSON payload:

```json
{
  "url": "https://your-server.example.com",
  "token": "vsa_live_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
  "label": "player-display-name"
}
```

| Field | Required | Description |
|---|---|---|
| `url` | Required | Base URL of the ingestion server (no trailing slash; `https://` required in production, `http://127.0.0.1` / `http://localhost` allowed for local development only) |
| `token` | Required | Per-player Bearer token (recommended: `vsa_live_` prefix + 256-bit random value; store only the SHA-256 hash in the server database) |
| `label` | Optional | Display label shown in the agent UI (e.g. player display name) |

> As a fallback, the agent UI also supports manual `url` + `token` input.

---

## 3. Server-Side Authentication & Security Requirements

- Authenticate requests using **per-user Bearer tokens**, separate from browser cookie sessions.
- Support per-user token rotation and revocation; return `401 Unauthorized` for revoked or invalid tokens.
- Raw match detail JSON files range from tens of KB to several MB. Recommended request limits: ~8 MB compressed / ~16 MB decompressed.
- The server should accept `Content-Encoding: gzip` (and plain JSON as fallback).

---

## 4. Endpoints

### 4.1 Connectivity Check & PUUID Linking: `GET /api/client-matches/ping`

Used during setup validation, manual connection tests, and optional PUUID auto-linking.

**Request Headers**

| Header | Required | Description |
|---|---|---|
| `Authorization` | Required | `Bearer <token>` |
| `X-Client-Version` | Recommended | Agent version (e.g. `0.1.0`) |
| `X-Riot-PUUID` | Optional | Logged-in account PUUID (36-char UUID) read from the local Riot client |

**Responses**

- `200 OK`
  ```json
  {
    "ok": true,
    "serverVersion": "1.0.0",
    "user": {
      "discordId": "123456789012345678",
      "displayName": "PlayerA",
      "slug": "playera"
    },
    "linkedPuuid": "00000000-0000-4000-8000-000000000001"
  }
  ```
- `401 Unauthorized` (invalid or revoked token)
  ```json
  {
    "ok": false,
    "error": "invalid_token",
    "message": "Token is invalid or revoked. Please issue a new setup code."
  }
  ```

---

### 4.2 Match Detail Upload: `POST /api/client-matches`

Uploads the raw JSON retrieved from the Riot PD API (`/match-details/v1/matches/{matchId}`) after a match ends.

**Request Headers**

| Header | Required | Description |
|---|---|---|
| `Authorization` | Required | `Bearer <token>` |
| `Content-Type` | Required | `application/json` |
| `Content-Encoding` | Recommended | `gzip` (agent compresses requests with gzip by default) |
| `X-Match-Id` | Required | Match UUID (idempotency key) |
| `X-Client-Version` | Recommended | Agent version |

**Request Body (JSON)**

```json
{
  "schemaVersion": 1,
  "clientVersion": "0.1.0",
  "capturedAt": "2026-12-30T18:30:00Z",
  "uploader": {
    "puuid": "00000000-0000-4000-8000-000000000001",
    "region": "ap",
    "shard": "ap"
  },
  "matchId": "00000000-0000-4000-8000-000000000000",
  "matchDetails": {
    "matchInfo": { "...": "..." },
    "players": [ "..." ],
    "teams": [ "..." ],
    "roundResults": [ "..." ],
    "kills": [ "..." ]
  }
}
```

**Response Codes & Agent Behavior**

| HTTP Status | `status` | Meaning | Agent Behavior |
|---|---|---|---|
| `201 Created` | `"imported"` | Newly ingested | Mark uploaded, remove from queue, show tray notification |
| `200 OK` | `"duplicate"` | Already ingested (`matchId` / fingerprint match) | Treat as **success**, remove from queue |
| `200 OK` | `"imported"` | Newly ingested (compatibility for servers returning 200) | Mark uploaded, remove from queue, show tray notification |
| `422 Unprocessable Entity` | `"rejected"` | Rejected by server policy (e.g. insufficient roster players) | **Do not retry**; record rejection reason and remove from queue |
| `400 Bad Request` | `"invalid_payload"` | Malformed payload | **Do not retry**; record error and remove from queue |
| `401 Unauthorized` / `403 Forbidden` | `"unauthorized"` | Revoked token or insufficient permission | **Pause** upload queue and notify the user to re-link |
| `429 Too Many Requests` / `5xx` / network error | - | Transient failure (server restarting, offline, etc.) | Keep in queue and **auto-retry** with exponential backoff (`30s -> 1m -> 2m -> 5m -> 15m` max; `Retry-After` capped at `1h`) |

> Note: Even on HTTP `200`/`201`, if the JSON body's `status` is neither `"imported"` nor `"duplicate"` (for example, an HTML captive portal response), the agent does not mark the match as uploaded and schedules a retry.

**Success Response Example (`201 Created` / `200 OK`)**

```json
{
  "status": "imported",
  "matchId": "00000000-0000-4000-8000-000000000000",
  "messageId": "match:00000000-0000-4000-8000-000000000000",
  "summary": {
    "map": "Ascent",
    "allyScore": 13,
    "enemyScore": 11,
    "result": "win"
  }
}
```

**Rejected Response Example (`422 Unprocessable Entity`)**

```json
{
  "status": "rejected",
  "matchId": "00000000-0000-4000-8000-000000000000",
  "reason": "insufficient_roster_players",
  "message": "Excluded because fewer than 3 registered roster players were on the ally team."
}
```
