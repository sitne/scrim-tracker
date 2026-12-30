# scrim-tracker サーバー連携 API 仕様書

[English](VM_API_SPEC.md) | **日本語**

本書は、選手 PC 上で常駐する Go 製エージェント（`scrim-tracker`）と、試合データを受信するチーム分析サーバー間の HTTP 連携プロトコル契約を定義します。

---

## 1. 全体フロー

1. ユーザーがチーム分析サーバーの Web 画面等で **個人用の連携コード** を発行する。
2. 発行された 1 行の連携コード（`vsa1_...`）を `scrim-tracker` の初回セットアップ画面に貼り付ける。
3. `scrim-tracker` は `GET /api/client-matches/ping` で疎通・紐付けを確認し、設定をローカル保存する。
4. 以降はバックグラウンド常駐し、カスタム試合終了を自動検知して試合詳細 JSON を取得する。
5. 生 JSON をローカルへ原子的退避保存した上で、`POST /api/client-matches` へ gzip 圧縮して送信する。
6. サーバーが停止中・オフライン時はローカル永続キューに保持し、復旧後に指数バックオフで自動再送する。
7. 同じ試合にチーム内複数メンバーがエージェントを起動していても、`matchId`（およびサーバー側の重複判定）で冪等に重複排除される。

---

## 2. 連携コード（Setup Code）フォーマット

選手が URL やトークンを個別に手入力しなくて済むよう、1 本の文字列にまとめる。

```text
vsa1_<base64url_no_padding(JSON)>
```

JSON ペイロード:

```json
{
  "url": "https://your-server.example.com",
  "token": "vsa_live_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
  "label": "player-display-name"
}
```

| フィールド | 必須 | 説明 |
|---|---|---|
| `url` | 必須 | 受信サーバーのベース URL（末尾スラッシュなし。本番は `https://` 必須、開発時のみ `http://127.0.0.1` / `http://localhost` 許可） |
| `token` | 必須 | 選手個別の Bearer トークン（推奨: `vsa_live_` プレフィックス + 256bit ランダム値。サーバー DB には SHA-256 ハッシュのみ保存） |
| `label` | 任意 | UI 表示用のラベル（例: プレイヤー表示名） |

> フォールバックとして、エージェント側 UI では `url` と `token` の個別入力も受け付ける。

---

## 3. 認証・セキュリティ要件（サーバー側）

- 認証は **ユーザー単位の Bearer トークン** とし、Cookie セッションとは分離する。
- トークンはユーザー単位で再発行・失効できること。失効済みトークンには `401 Unauthorized` を返す。
- 試合詳細 JSON は数十 KB〜数 MB になるため、リクエストボディ上限は圧縮後 8MB / 解凍後 16MB 程度を推奨する。
- サーバーは `Content-Encoding: gzip`（および非圧縮 JSON）を受理できること。

---

## 4. エンドポイント仕様

### 4.1 疎通確認 & PUUID 紐付け: `GET /api/client-matches/ping`

エージェントのセットアップ検証、および接続テスト・PUUID 自動紐付けに使用する。

**リクエストヘッダ**

| ヘッダ | 必須 | 説明 |
|---|---|---|
| `Authorization` | 必須 | `Bearer <token>` |
| `X-Client-Version` | 推奨 | エージェントバージョン（例: `0.1.0`） |
| `X-Riot-PUUID` | 任意 | ローカルクライアントから取得したログイン中アカウントの PUUID（36文字 UUID） |

**レスポンス**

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
- `401 Unauthorized`: トークン不正・失効
  ```json
  {
    "ok": false,
    "error": "invalid_token",
    "message": "連携トークンが無効または失効しています。再発行してください。"
  }
  ```

---

### 4.2 試合詳細アップロード: `POST /api/client-matches`

試合終了後に取得した Riot PD API `/match-details/v1/matches/{matchId}` の生 JSON を送信する。

**リクエストヘッダ**

| ヘッダ | 必須 | 説明 |
|---|---|---|
| `Authorization` | 必須 | `Bearer <token>` |
| `Content-Type` | 必須 | `application/json` |
| `Content-Encoding` | 推奨 | `gzip`（エージェントは既定で gzip 圧縮送信） |
| `X-Match-Id` | 必須 | 試合の `matchId`（UUID、冪等キー） |
| `X-Client-Version` | 推奨 | エージェントバージョン |

**リクエストボディ（JSON）**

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

**レスポンスコードとエージェント側の挙動**

| HTTP ステータス | `status` | 意味 | エージェントの挙動 |
|---|---|---|---|
| `201 Created` | `"imported"` | 新規取り込み成功 | 成功として記録、キューから削除、トレイ通知 |
| `200 OK` | `"duplicate"` | 同一 `matchId` 等で登録済み | **成功扱い**（重複送信完了）、キューから削除 |
| `200 OK` | `"imported"` | 新規取り込み成功（200 返却サーバー向け互換） | 成功として記録、キューから削除、トレイ通知 |
| `422 Unprocessable Entity` | `"rejected"` | 対象外（ロスター条件未達等）で棄却 | **再送しない**（恒久棄却として理由を記録、キューから削除） |
| `400 Bad Request` | `"invalid_payload"` | スキーマ不正 | **再送しない**（エラー記録、キューから削除） |
| `401 Unauthorized` / `403 Forbidden` | `"unauthorized"` | トークン失効・権限不足 | キューを**一時停止**し、ユーザーへ「連携コード再設定」を通知 |
| `429 Too Many Requests` / `5xx` / ネットワーク障害 | - | 一時障害（サーバー再起動中・オフライン等） | **キューに残して指数バックオフで自動再送**（30s → 1m → 2m → 5m → 最大 15m、`Retry-After` は最大 1h で上限） |

> 注意: HTTP `200`/`201` でも JSON の `status` が `"imported"` / `"duplicate"` のいずれでもない場合（キャプティブポータル HTML 等）、エージェントは成功扱いせず一時エラーとして再送待ちにします。

**成功レスポンス例（`201 Created` / `200 OK`）**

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

**棄却レスポンス例（`422 Unprocessable Entity`）**

```json
{
  "status": "rejected",
  "matchId": "00000000-0000-4000-8000-000000000000",
  "reason": "insufficient_roster_players",
  "message": "ロスター登録メンバーが味方に3人未満のため集計対象外としました"
}
```
