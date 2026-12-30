# GetNote Free Audio Bridge & Summary Auto-Fill Spec (Phase 2)

- **Status**: Draft (Phase 2)
- **Date**: 2026-12-30
- **Prerequisites**: Phase 1 (`docs/design/audio-attachment-transcription.md`)
- **Scope**: `MemosEcho` (iOS / Apple Watch) → `Memos` → `memos-asr-bridge` (GetNote PC/Web protocol primary + DashScope fallback) → Memos Option A auto-fill

---

## 1. Goal & End-to-End Flow

Enable **zero-click automatic free speech-to-text + AI summarization** for voice recordings created in `MemosEcho` (Apple Watch / iPhone) or uploaded to Memos Web, **maximizing existing free quotas with zero accidental paid billing**:

- **Tier 1 (Primary)**: **GetNote (得到大脑 / `biji.com`)** free monthly audio quota (**600 min/month**, resets monthly, up to 3h/file) — produces both raw transcript (`text`) and structured AI summary (`summary`).
- **Tier 2 (Free Fallback)**: **Alibaba DashScope `paraformer-v2`** existing free quota (10 hours / 36,000s within 90-day validity) via zero-cost one-time signed temporary URL on `https://memos.example.com/_asr_tmp/<one-time-token>.mp3` — produces raw transcript (`text`, `summary: ""`).
- **Hard No-Paid-Fallback Policy**: When both GetNote and `paraformer-v2` are unavailable or out of free quota, **fail and pause transcription rather than falling back to paid `qwen3-asr-flash`** (no silent paid billing; manual/opt-in paid fallback remains disabled by default via `allowPaidFallback: false`).

```text
Apple Watch / iPhone MemosEcho
  │  Default server-async mode: upload raw .m4a + create memo (#tag) in ~1s (NO duplicate /api/ai:transcribe!)
  │  Later pull/refresh memo by memoName to display server-generated summary & transcript on iPhone
  ▼
Memos Backend (127.0.0.1:5230)
  │  Single auto-enqueued background audio transcription job (Phase 1)
  │  POST http://127.0.0.1:<bridge-port>/v1/audio/transcriptions
  ▼
Upgraded memos-asr-bridge (127.0.0.1:<bridge-port>)
  ├─ [Tier 1] GetNote PC/Web Audio Pipeline (serial, concurrency=1)
  │    1. Check auth & cooldown; silent-refresh JWT via 90-day refresh_token
  │    2. ffmpeg -> mono 16kHz 64k MP3 + duration_ms (parsed from ffmpeg stderr, no ffprobe required)
  │    3. GET  /voicenotes/pc/v1/audio/upload_audio_token (PC signed headers)
  │    4. PUT  <oss_put_url> (Content-Type: audio/mp3 + X-Oss-Callback)
  │    5. POST /voicenotes/pc/v1/asr/file -> raw transcript (`text`)
  │    6. POST /voicenotes/pc/v1/notes/polish/stream (SSE) -> AI summary (`summary`)
  ├─ [Tier 2] DashScope paraformer-v2 (free quota fallback, no OSS needed)
  │    1. Register MP3 in memory under 128-bit random one-time token (TTL 90s, max 2 GETs, immediate delete on completion)
  │    2. Expose via reverse proxy https://memos.example.com/_asr_tmp/<token>.mp3 -> 127.0.0.1:<bridge-port>
  │    3. Submit DashScope async file transcription task (`model: paraformer-v2`, `file_urls: [tmpUrl]`)
  │    4. Poll task until SUCCEEDED, fetch transcription JSON -> raw transcript (`text`, `summary: ""`)
  │    5. Immediately purge one-time token in `finally`
  └─ [Hard Stop] If both Tier 1 & Tier 2 unavailable / quota exhausted (`allowPaidFallback: false`):
       Return clear 503/429 error (no paid qwen3-asr-flash call); audio stays safely saved in Memos for retry.
  ▼
Memos Persistence & Option A Auto-Fill
  ├─ Attachment (`attachment.payload.transcription`):
  │    • `text`     = full raw transcript (always stored, collapsed by default)
  │    • `summary`  = AI structured summary (stored for audit / manual re-insert)
  │    • `provider` = "getnote" | "paraformer-v2"
  └─ Memo body (Option A):
       • If linked memo has NO substantive body text (empty or only `#tag` lines like `#通勤复盘`):
         preserve existing `#tag` lines and append `summary` automatically.
       • If linked memo already has user-written body text:
         NEVER overwrite or modify memo content; keep `summary` in attachment card.
```

---

## 2. Locked Product Decisions

1. **Architecture (Option 1 + Zero-Paid-Billing Guard)**: Protocol-level bridge inside the local `memos-asr-bridge` (`127.0.0.1:<bridge-port>`) with free-only cascade `providerOrder = ["getnote", "paraformer-v2"]` and `allowPaidFallback = false`. When both free tiers fail or exhaust free quota, mark transcription `FAILED` and pause rather than incurring paid charges.
2. **One-Time Temporary URL for `paraformer-v2`**: Reverse proxy (Nginx) exposes strict regex `location ~ "^/_asr_tmp/[0-9a-f]{32}\.mp3$"` proxied to `127.0.0.1:<bridge-port>`. Tokens are 128-bit hex random, in-memory only, TTL 90s, strictly single-use/bounded reads, and deleted immediately once `paraformer-v2` finishes or fails.
3. **Summary Placement (Placement A — flomo-like)**:
   - When `summary` is returned AND the parent memo has no substantive body text (either empty or **tag-only**, e.g. `#通勤复盘` sent by `MemosEcho`), automatically write `summary` into the memo body while preserving any existing `#tag` lines.
   - When the parent memo already contains user-written prose, do **not** modify the memo body.
   - Full raw transcript `text` always stays in the collapsible audio attachment card (default collapsed, per Phase 1).
4. **End-to-End Client Alignment (`MemosEcho` / `MemosWatch`)**:
   - Eliminate duplicate ASR calls: `MemosEcho` defaults to **server-side async transcription** (uploads raw `.m4a` + creates memo with `#tag` in ~1s without calling `/api/ai:transcribe` a second time).
   - Add server sync refresh in `MemosEcho` so synced voice items can pull back the server-generated memo content & attachment transcript/status (`GET /api/memos/{uid}`) for display in iPhone Outbox/Home views.
5. **Zero SQL DDL migrations**: All new fields live inside `attachment.payload` JSON (`storepb.AttachmentPayload`).
6. **Backward compatibility**: `memos-asr-bridge` keeps standard OpenAI `POST /v1/audio/transcriptions` compatibility (`text` preserved); extra fields (`summary`, `provider`, `source_note_id`) are additive.

---

## 3. Component 1: Upgraded `memos-asr-bridge` (Local Bridge Service)

Deploy location: `<bridge-dir>` (managed by host service daemon, Node v24 ESM, zero heavy dependencies).

### 3.1 Auth & Credential Storage
- File: `<data-dir>/getnote-auth.json` (mode `0600`, never logged, never committed).
- Schema:
  ```json
  {
    "accessToken": "<jwt>",
    "refreshToken": "<opaque>",
    "refreshTokenExpireAt": 1806364800,
    "updatedAt": "2026-12-30T02:20:00Z"
  }
  ```
- **Bootstrap CLI helper** (`node scripts/import-getnote-auth.mjs`):
  - Supports two non-chat, local-only setup paths:
    1. Reading from local macOS GetNote Desktop LevelDB (`~/Library/Application Support/iget-biji-desktop/Local Storage/leveldb`) or browser-exported JSON file (`0600`).
    2. Interactive hidden prompt on local terminal writing directly to `<data-dir>/getnote-auth.json` (`0600`).
  - Never print full tokens to stdout/stderr/logs.
- **Silent Refresh**:
  - Decode JWT `exp` locally; if missing or `< 5 minutes` remaining, call:
    `POST https://notes-api.biji.com/account/v2/web/user/auth/refresh`
    with `{"refresh_token": "<refreshToken>"}` and desktop headers.
  - Persist rotated `accessToken` (and updated `refreshToken` if returned) atomically (`write temp + chmod 0600 + rename`).
  - Refresh lock: serialize refresh calls in-process so concurrent requests never double-rotate `refresh_token`.

### 3.2 GetNote PC Audio Pipeline (Primary)
Reference implementation verified in `yisnap/getnote-transcribe-skill`:

1. **Serial Queue**: Enforce `getnoteConcurrency = 1` (FIFO queue) so personal usage stays strictly low-rate and never triggers burst anti-abuse checks.
2. **Transcode**: Reuse local `ffmpeg` (`<ffmpeg-bin>`) to produce a single mono MP3 (`-vn -ar 16000 -ac 1 -b:a 64k -c:a libmp3lame`). Extract `duration_ms` via `ffprobe` (or fallback parsing `Duration:` from `ffmpeg` stderr if `ffprobe` is absent).
3. **Upload Token**:
   - Compute base64 MD5 of the MP3 bytes.
   - `GET https://get-notes.luojilab.com/voicenotes/pc/v1/audio/upload_audio_token?content_md5=<base64_md5>` with PC signed headers (`X-PCAPP-Timestamp`, `X-PCAPP-Nonce`, `X-PCAPP-Signature`, `Authorization: Bearer <jwt>`).
   - Parse `put_url`, `callback`, `audio_url`.
4. **OSS Upload**:
   - `PUT <put_url>` with `Content-Type: audio/mp3` (exact match required by OSS signature) and `X-Oss-Callback: <callback>`.
5. **ASR Recognition**:
   - `POST https://get-notes.luojilab.com/voicenotes/pc/v1/asr/file` with `{"path": "<audio_url>"}` (PC signed headers).
   - Extract full raw transcript `text` (joining sentence/segment text cleanly).
6. **AI Summary Polish Stream (Optional toggle, default `true`)**:
   - `POST https://get-notes.luojilab.com/voicenotes/pc/v1/notes/polish/stream` (SSE) with `asr_content`, `audio_url`, `duration_ms`, `title` (derived from filename).
   - Collect streamed markdown summary (`summary`) and resulting GetNote `note_id` (`source_note_id`).
   - **Partial-success resilience**: If Step 5 (`asr/file`) succeeded with `text` but Step 6 (`polish/stream`) fails or times out, still return `{ text, summary: "", provider: "getnote" }` instead of discarding the free transcript!

### 3.3 Tier 2 Free Fallback: DashScope `paraformer-v2` + One-Time Temp URL
When GetNote is unconfigured, in cooldown, or fails in steps 1–5, fall back to **`paraformer-v2`** (free 10-hour / 36,000s quota):
1. **One-Time Temp Audio Store (`GET /_asr_tmp/<token>.mp3`)**:
   - Store the transcoded MP3 buffer in memory keyed by a 128-bit cryptographic random hex token (`crypto.randomBytes(16).toString("hex")`).
   - Endpoint `GET /_asr_tmp/:token.mp3` does **not** require `Authorization` header (DashScope pulls it externally), **only** validates the exact unguessable 32-hex-char token, checks TTL (`90s`), caps reads (`maxReads = 2` for HEAD/GET), streams `audio/mpeg`, and rejects everything else with `404` (no directory listing, no path traversal, no disk writes).
   - Always delete the token immediately in `finally` once DashScope finishes or fails.
   - Base URL configurable via `publicTmpBaseUrl` (default `https://memos.example.com/_asr_tmp`).
2. **DashScope Async Transcription Call**:
   - `POST ${dashscopeBaseUrl}/api/v1/services/audio/asr/transcription`
     - Headers: `Authorization: Bearer ${dashscopeApiKey}`, `Content-Type: application/json`, `X-DashScope-Async: enable`
     - Body: `{ "model": "paraformer-v2", "input": { "file_urls": [tmpUrl] }, "parameters": { "language_hints": [language] } }`
   - Poll `GET ${dashscopeBaseUrl}/api/v1/tasks/${task_id}` every `1.5s` (up to `180s`) until `SUCCEEDED` or `FAILED`.
   - On `SUCCEEDED`, fetch `results[0].transcription_url`, extract `transcripts[].text`, join cleanly, and return `{ text, summary: "", language, provider: "paraformer-v2" }`.
3. **No-Paid-Billing Fuse**:
   - If DashScope returns quota/free-tier exhausted (`Arrearage`, `Quota`, `FreeTier`, `AllocationQuota`, HTTP 403/429 quota), immediately put `paraformer-v2` into 6h cooldown and **do NOT fall back to paid `qwen3-asr-flash`** (`allowPaidFallback: false` by default).
   - Return HTTP `503` with clear message (`free transcription quota exhausted or providers unavailable; paid fallback disabled`).

### 3.4 Automatic Cooldown & Alerting

| Failure Type | Cooldown Duration | Next Action |
| :--- | :--- | :--- |
| GetNote auth missing / `refresh_token` expired / 401/403 `LoginRequired` | Until `getnote-auth.json` mtime changes (or 6h) | Immediate fallback to `paraformer-v2`; optional webhook alert (max 1/day) |
| GetNote monthly 600-min quota exhausted | 6 hours | Immediate fallback to `paraformer-v2`; optional webhook alert (max 1/day) |
| GetNote 429 / risk control | 60 minutes | Immediate fallback to `paraformer-v2` (no retry loop) |
| GetNote transient network / 5xx / timeout | 5 minutes | Immediate fallback to `paraformer-v2` |
| `paraformer-v2` quota/free-tier exhausted | 6 hours | Hard stop (`allowPaidFallback=false`), return 503; optional webhook alert |
| `paraformer-v2` transient error / timeout | 2 minutes | Hard stop (`allowPaidFallback=false`), return 503 |

### 3.5 Bridge HTTP Contract
- `POST /v1/audio/transcriptions` (existing Bearer token auth via `<data-dir>/asr-bridge.token`):
  - Accepts existing multipart form (`file`, `model`, `language`, `prompt`).
  - Optional form field `mode`: `auto` (default: `providerOrder = ["getnote", "paraformer-v2"]`), `asr_only` (skip GetNote polish), `paraformer` (force `paraformer-v2` for testing).
  - Returns HTTP `200`:
    ```json
    {
      "text": "完整逐字稿...",
      "summary": "整理后的 AI 总结...",
      "language": "zh",
      "provider": "getnote",
      "source_note_id": "1912003447071346264"
    }
    ```
- `GET /_asr_tmp/<32-hex>.mp3` (no Bearer token, unguessable 128-bit one-time token, TTL 90s, memory-only): serves temporary MP3 solely for DashScope `paraformer-v2`.
- `GET /health` (localhost + Bearer token): returns non-sensitive status for `getnote`, `paraformer-v2`, `allowPaidFallback`, active cooldowns, and last error.

---

## 4. Component 2: Memos Backend Changes (`clawbotai/memos`)

### 4.1 Proto Extensions (Zero SQL Migration)
1. `proto/store/attachment.proto` — extend `AttachmentTranscription`:
   ```protobuf
   message AttachmentTranscription {
     AttachmentTranscriptionStatus status = 1;
     string text = 2;
     string error = 3;
     string model = 4;
     int64 updated_ts = 5;
     string summary = 6;
     string provider = 7;
     int32 summary_applied_memo_id = 8;
   }
   ```
2. `proto/api/attachment_service.proto` — extend `AttachmentTranscription`:
   ```protobuf
   message AttachmentTranscription {
     // existing fields 1..5 unchanged
     string summary = 6 [(google.api.field_behavior) = OUTPUT_ONLY];
     string provider = 7 [(google.api.field_behavior) = OUTPUT_ONLY];
   }
   ```
3. Regenerate with `cd proto && buf generate && buf lint`.

### 4.2 STT Response Parsing (`provider/ai/stt`)
- Extend `stt.Response` with optional fields:
  ```go
  type Response struct {
      Text     string
      Summary  string
      Provider string
  }
  ```
- In `provider/ai/stt/openai/openai.go`, unmarshal the HTTP JSON body into a struct capturing `text`, optional `summary`, and optional `provider` (standard OpenAI endpoints omit `summary`/`provider` and keep working identically).
- Increase `transcriptionTimeout` in `server/api/attachment_transcription.go` to `240s` (4 minutes) to comfortably cover transcode + OSS upload + ASR + SSE polish stream on longer recordings.

### 4.3 Placement A Auto-Fill Logic (Tag-Safe & Race-Free)

#### Substantive Body Detection (`isMemoBodyEffectivelyEmpty`)
`MemosEcho` creates voice memos whose initial content is either `""` or tag-only lines such as `#闪念` or `#工作 #语音` (see `MemosEcho/SyncEngine.swift`). Therefore, "empty body" MUST recognize tag-only content:
- Split `memo.Content` by newline.
- Strip lines that are empty/whitespace-only OR consist solely of one or more `#tag` tokens separated by whitespace (matching Memos tag syntax `#[^\s#]+`, excluding Markdown headings like `# Title` where `#` is followed by whitespace!).
- If **zero** non-empty lines remain → `isMemoBodyEffectivelyEmpty(content) == true`.
- Examples:
  - `""` → empty (`true`) → auto-fill becomes `"<summary>"`
  - `"#闪念"` → empty (`true`) → auto-fill becomes `"#闪念\n\n<summary>"`
  - `"#工作/复盘 #语音\n"` → empty (`true`) → auto-fill becomes `"#工作/复盘 #语音\n\n<summary>"`
  - `"# 会议标题"` → **not** empty (`false`, Markdown H1 heading!) → do not modify
  - `"#闪念\n\n我自己写的笔记"` → **not** empty (`false`) → do not modify

#### Dual Convergence Points (Eliminating Upload-vs-CreateMemo Race)
Because `MemosEcho` uploads the attachment first (`POST /api/attachments`, `MemoID == nil`) and creates the memo ~1s later (`POST /api/memos`), auto-fill MUST run idempotently at **both** convergence points:

1. **Point 1 — `finishTranscription` (most common: Memo already exists when GetNote finishes)**:
   - After saving `COMPLETED` transcription (with `Text`, `Summary`, `Provider`), if `a.MemoID != nil && tr.Summary != "" && tr.SummaryAppliedMemoId == 0`:
     - Call `s.tryApplyTranscriptionSummaryToMemo(ctx, a, *a.MemoID)`.
2. **Point 2 — `CreateMemo` / `SetMemoAttachments` (fast audio finished before memo bind)**:
   - After linking attachments to a memo, for any newly bound attachment whose `Transcription.Status == COMPLETED && Summary != "" && SummaryAppliedMemoId == 0`:
     - Call `s.tryApplyTranscriptionSummaryToMemo(ctx, a, memo.ID)`.

#### Atomic Guard & Re-Transcribe Behavior
Inside `tryApplyTranscriptionSummaryToMemo(ctx, attachment, memoID)`:
- Serialize per memo (in-process lock keyed by `memoID`) so two audio attachments on the same memo never clobber each other.
- Re-read latest `memo` and latest `attachment` from store.
- Verify `tr.SummaryAppliedMemoId == 0` and `isMemoBodyEffectivelyEmpty(memo.Content)`.
- Construct updated content (`trimmedTags + "\n\n" + summary` or `summary`), run `memopayload.RebuildMemoPayload` (so any tags/links/properties inside the summary are indexed properly!), save via `s.Store.UpdateMemo`, then mark `tr.SummaryAppliedMemoId = memoID` on the attachment via `s.Store.UpdateAttachment`, and broadcast `s.SSEHub.publishMemoChanged()`.
- **Manual `重新识别` (`TranscribeAttachment`)**: Preserve `SummaryAppliedMemoId` from previous transcription (if already applied to a memo, manual re-transcribe updates the attachment's `text` and `summary` only and never overwrites the memo body; user can click 「插入总结」/「插入正文」 manually).

---

## 5. Component 3: Memos Frontend Adjustments

Keep the Phase 1 flomo-style collapsible audio card (**default collapsed**) clean and minimal:
- **Top bar**: unchanged (`▶`, scrubber, duration, status / `展开 ∨` / `收起 ∧`).
- **Expanded body**:
  - Still shows the full raw transcript (`text`) in muted text (same as flomo screenshot).
  - If `summary` is present and differs from `text`, optionally show a subtle compact source tag (e.g. `Get笔记`) and provide:
    - **`插入总结`** (when `summary` is non-empty and user can manage memo — appends `summary` into memo body via the existing serialized `enqueueMemoInsert` queue)
    - **`插入原文`** (renamed or kept as **`插入正文`** when no `summary`; when `summary` exists, distinguish clearly between `插入总结` and `插入原文` so the user knows which one is appended)
    - **`重新识别`** · **`复制`** · **`下载`** · playback speed.
- Keep `AudioAttachmentItem` concise and responsive at `375px` mobile width.

---

## 6. Component 4: `MemosEcho` (iOS / watchOS Client)

### 6.1 Eliminate Duplicate ASR Calls (Default Server-Async Mode)
- In `AppConfig.swift`:
  - Add `public var preferServerAsyncTranscription = true` (default `true`; backwards-compatible decoding via `decodeIfPresent ?? true`).
- In `SyncEngine.swift`:
  - When `item.kind == .voice`:
    - Upload `.m4a` via `client.upload(audio, filename: filename)`.
    - **If `config.preferServerAsyncTranscription` is `true` (default)**: Do **NOT** call `client.transcribe(...)` from the client! Immediately create the memo with `#tag` header + `attachment` in ~1s. Mark `item.status = .synced` (or keep a lightweight `transcriptionStatus` field on `RecordingItem`: `.pending` / `.completed` / `.failed`, default `.pending` when server has `aiFeatures.transcription == true`).
    - **If `config.preferServerAsyncTranscription` is `false`**: Preserve legacy client-side `client.transcribe(...)` behavior for users pointing at older Memos servers without automatic server-side transcription.

### 6.2 Pull Back Server Results to iPhone UI
- In `MemosAPIClient.swift`:
  - Add `public func fetchMemo(name: String) async throws -> RemoteMemoSnapshot` calling `GET /api/{name}` (e.g. `GET /api/memos/{uid}`), decoding `content` and `attachments[].transcription` (`status`, `text`, `summary`, `provider`, `error`).
- In `PhoneConnectivityManager` / `OutboxStore` / `HomeView` & `OutboxView`:
  - Store optional `summary: String?`, `transcriptionStatus: String?`, `transcriptionProvider: String?` on `RecordingItem` (all optional for full Codable backwards compatibility with existing saved items).
  - After a voice item syncs (and on view appear / pull-to-refresh for items whose `transcriptionStatus == "PENDING"` or missing text), refresh via `fetchMemo(name:)` and update local `RecordingItem` with the server-generated summary/body and transcript!
  - In `SettingsView.swift`: Add a clear toggle/description under AI settings: 「服务端后台识别（推荐）」— explaining that audio uploads immediately and is transcribed/summarized once on the server without duplicate quota consumption.
- Verification: `bash Scripts/verify.sh` (`swift test` + `xcodebuild` full bundle build).

---

## 7. Security, Privacy & Risk Controls

1. **Secret hygiene**: `<data-dir>/getnote-auth.json` is `0600` under `<data-dir>/`; never echoed in HTTP responses, logs, or chat.
2. **Account safety (anti-ban)**:
   - Hard `concurrency = 1` on GetNote requests; optional minimum spacing (`2s`) between consecutive uploads.
   - Never retry 401/403/429/risk-control errors in a loop; immediately enter cooldown and fall back to DashScope.
   - Intended strictly for personal recording volume (a few to a few dozen recordings/day), well within the 600 min/month free tier.
3. **Graceful degradation**: If GetNote changes its PC/Web protocol or deprecates endpoints, the bridge automatically falls back to DashScope `paraformer-v2` with zero user data loss and zero broken uploads (and never silently incurs paid `qwen3-asr-flash` charges while `allowPaidFallback` is `false`).
4. **Rollback**: Keep `<bridge-dir>/server.mjs.bak` and `<memos-dir>/memos.bak` before deploying; rollback takes one `mv` + daemon restart.

---

## 8. Implementation & Verification Plan

### Phase 2A — POC Verification (Before Full Integration)
1. Initialize `<data-dir>/getnote-auth.json` (`0600`) with user's GetNote Web/Desktop session (locally on host, never pasted in chat).
2. Run a standalone dry-run + 1 short test `.m4a` upload via the GetNote PC pipeline to verify current endpoint reachability, OSS PUT signature, `asr/file` transcript, and `polish/stream` summary response structure.

### Phase 2B — Bridge Implementation (`memos-asr-bridge`)
1. Mirror `memos-asr-bridge` cleanly in repo, implement GetNote client (JWT refresh, PC signing, ffmpeg MP3 transcode, OSS PUT, ASR, polish SSE), serial queue, cooldown manager, DashScope fallback, and `/health` endpoint.
2. Add unit tests (mocking GetNote + OSS + SSE + DashScope fallback + refresh rotation + cooldown).

### Phase 2C — Memos Backend & Frontend (`clawbotai/memos`)
1. Update `proto/store/attachment.proto` and `proto/api/attachment_service.proto`, run `buf generate && buf lint`.
2. Extend `provider/ai/stt/openai` to parse optional `summary` & `provider`.
3. Implement `isMemoBodyEffectivelyEmpty` + dual-convergence `tryApplyTranscriptionSummaryToMemo` + unit/race tests (`go test -race ./server/... ./provider/...`).
4. Update `AudioAttachmentItem.tsx` & i18n & Vitest tests (`pnpm lint && pnpm test && pnpm release`).

### Phase 2D — Deploy & End-to-End Test
1. Deploy upgraded `memos-asr-bridge` and rebuilt `memos` binary (with DB + binary backups).
2. Turn off client-side transcription in `MemosEcho` → record a 15s test voice note on iPhone/Watch → verify:
   - Upload completes in ~1–2s with `#tag` memo created.
   - Within ~10–20s, memo body automatically receives GetNote's AI summary (keeping `#tag`), and the collapsed audio card holds the full raw transcript (`provider=getnote`).
   - Verify non-empty memo body is never overwritten.
   - Simulate GetNote cooldown/error → verify seamless fallback to DashScope `paraformer-v2`.
