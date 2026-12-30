# Audio Attachment Transcription Design Spec

- **Status**: Draft (Phase 1)
- **Date**: 2026-12-30
- **Reference UX**: flomo audio note card (collapsible player + persisted raw transcript + action bar)

---

## 1. Background & Problem Statement

In upstream Memos `26.11.3`, speech-to-text transcription has four usability gaps:

1. **Mutually exclusive recording vs. transcription**: In `AudioRecorderPanel`, clicking "Transcribe" discards the audio file after inserting text, while clicking "Stop" keeps the audio as a local attachment without transcribing it.
2. **Newly uploaded local audio cannot be transcribed before saving**: `AttachmentListEditor` disables transcription for `item.isLocal` audio items; users must save the memo first and re-enter edit mode.
3. **No read-view transcription UX**: `AudioAttachmentItem` renders only a filename row and a modal audio player; there is no transcript display and no way to trigger or retry transcription from a memo card.
4. **No transcript persistence & inefficient transport**: Transcripts are only pasted once into memo markdown (and lost if the memo text is edited), and `transcriptionService.transcribeAttachment` downloads the audio to the browser only to re-upload it to `/api/ai:transcribe`.

## 2. Goals & Non-Goals (Phase 1)

### Goals (Phase 1)
- **Automatic background ASR after audio upload**: Whenever a supported audio attachment is uploaded (web editor, mobile, API, Shortcuts, etc.) and instance transcription is configured, the server automatically runs ASR in the background and persists the result on the attachment.
- **Decoupled storage (Option B)**: Persisted transcripts live on the **attachment** itself and never automatically overwrite or mutate the memo's markdown body.
- **flomo-inspired collapsible audio card (default collapsed)**: Upgrade `AudioAttachmentItem` to an inline rounded player card (`▶`, scrubber, duration, collapse/expand toggle) that defaults to **collapsed** and expands to show the persisted raw transcript and a lightweight action bar.
- **Card-level actions**:
  - **识别文字 / 重新识别 (Transcribe / Re-transcribe)**: Run or re-run ASR on the server directly from stored attachment bytes (no browser round-trip) and update the persisted transcript.
  - **插入正文 (Insert into memo)**: Explicitly append the transcript to the parent memo's markdown body (or set it if empty) without overwriting existing content.
  - **复制 (Copy)** & **下载 (Download)**.
- **Editor continuity**: Allow transcribing local (`isLocal`) audio files directly in the editor before saving, in addition to automatic post-upload transcription.
- **Zero SQL schema migrations**: Store transcription metadata inside existing `attachment.payload` JSON (`storepb.AttachmentPayload`).

### Non-Goals (Deferred to Phase 2)
- **AI 转写 (LLM polish/rewrite)**: Calling `text_generation` LLM to clean filler words and rewrite spoken transcripts into polished prose. Phase 1 reserves the UI action slot and data model extensibility for Phase 2.
- **Full-text search indexing of attachment transcripts**: Phase 1 focuses on display and explicit insertion into memo content; transcript search indexing can be evaluated later.

---

## 3. Interaction & Visual Design

### 3.1 Audio Card States (Read View — `AudioAttachmentItem`)

Each audio attachment renders as a subtle rounded card (`rounded-xl bg-mu-well/50 border border-mu-line/60 px-3 py-2.5`) inside the memo metadata area. **Default state is collapsed (`expanded = false`).**

#### Collapsed State (Default)

```text
┌─────────────────────────────────────────────────────────────┐
│  ▶  ━━●━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━  00:13      展开 ∨   │
└─────────────────────────────────────────────────────────────┘
```

Top bar elements (left to right):
1. **Play / Pause button**: Starts/pauses inline playback immediately (audio element remains mounted in the card).
2. **Inline progress scrubber**: Range slider synced with `currentTime / duration`.
3. **Duration display**: `00:13` when idle; `00:05 / 00:13` while playing (tabular numerals).
4. **Right-side status / toggle control** (varies by transcription state):
   - **`UNSPECIFIED` (not transcribed yet)**:
     - If user can manage attachment **and** instance transcription is enabled: show lightweight action **`识别文字`** (clicking starts transcription and expands card).
     - Otherwise: show **`展开 ∨`** (reveals filename, playback rate, and Download).
   - **`PENDING` (transcribing in background)**:
     - Show compact spinner + **`识别中…`** (clicking toggles expand to show status area).
   - **`COMPLETED`**:
     - Show **`展开 ∨`** (when expanded: **`收起 ∧`**).
   - **`FAILED`**:
     - Show subtle warning toggle **`识别失败 ∨`** (clicking expands to show error reason and retry).

#### Expanded State

```text
┌─────────────────────────────────────────────────────────────┐
│  ▶  ━━●━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━  00:13      收起 ∧   │
│                                                             │
│  向内求，其实就是输入、输出和健康三大主要方面的一个提升。        │
│                                                             │
│  重新识别   插入正文   复制   下载                  1x        │
└─────────────────────────────────────────────────────────────┘
```

Expanded body content by state:
- **`PENDING`**: Muted status row with spinner — `正在识别语音内容…`
- **`COMPLETED` (non-empty text)**: Selectable muted text block (`text-sm leading-relaxed text-mu-text-secondary whitespace-pre-wrap break-words`).
- **`COMPLETED` (empty text)**: Muted hint — `未检测到语音内容`.
- **`FAILED`**: Muted error hint showing user-friendly message (e.g., `语音识别失败：<reason>`).
- **`UNSPECIFIED`**: Muted hint — `尚未识别语音` (with primary action button if authorized).

Bottom action bar (shown when expanded):
- Left group (text/ghost compact links, flomo-style):
  1. **`重新识别`** (or **`识别文字`** when `UNSPECIFIED`, **`重试`** when `FAILED`): Visible when `canManage && canTranscribe && !attachment.externalLink`. Disabled while `PENDING`.
  2. **`插入正文`**: Visible when `canManageMemo && !pending && text.trim() !== ""` (including when a failed re-transcribe preserved a prior transcript). Appends transcript to parent memo content.
  3. **`复制`**: Visible when `!pending && text.trim() !== ""`. Copies transcript to clipboard with toast confirmation.
  4. **`下载`**: Always visible for non-empty source URL (`<a download>`).
  - *(Phase 2 slot: `AI 转写` will sit between `重新识别` and `插入正文`.)*
- Right group:
  - **Playback speed toggle** (`1x` → `1.25x` → `1.5x` → `2x` → `0.75x`, compact ghost button) + optional filename tooltip.

### 3.2 "插入正文" (Insert into Memo) Behavior
- Triggered explicitly by clicking **`插入正文`** on the expanded audio card.
- Calls `memoServiceClient.updateMemo` with `updateMask: ["content"]`:
  - If `memo.content.trim() === ""`: new content is `transcript`.
  - Otherwise: new content is `${memo.content.trimEnd()}\n\n${transcript}`.
- Never removes or modifies the audio attachment or its stored transcript.
- Shows success toast (`已插入正文`) and invalidates memo query cache.
- Guard against duplicate rapid clicks via local `isInserting` loading state.

### 3.3 Real-Time Status Updates
- **Primary path (SSE)**: When background ASR finishes (or fails), the backend broadcasts `s.SSEHub.publishMemoChanged()` (for memo-linked attachments). Existing SSE subscription refreshes memo queries, updating `attachment.transcription` automatically.
- **Fallback polling (for unlinked or delayed SSE)**: While any rendered `AudioAttachmentItem` is in `PENDING` state, the card polls `attachmentServiceClient.getAttachment({ name })` every `3s` (with a max cap of 2 minutes) and stops immediately once status transitions to `COMPLETED` or `FAILED`.

### 3.4 Editor View Behavior (`AttachmentListEditor` & `EditSession`)
- Keep existing audio recording flow working; additionally:
  - Enable the existing "Transcribe" action for `isLocal` audio files in `AttachmentListEditor` by routing local files to `transcriptionService.transcribeFile(localFile.file)` (still inserting into draft editor as before).
  - When the user uploads an audio file and clicks Save without manually transcribing, the backend upload (`CreateAttachment` / `UploadAttachment`) automatically kicks off background ASR so the published memo card immediately shows `识别中…` and transitions to `展开 ∨` once done.
  - Note: Uploading audio via `CreateAttachment` / `UploadAttachment` during editing starts background ASR right away; when the memo is subsequently saved, the attachment already has `PENDING` or `COMPLETED` transcript ready!

---

## 4. Data Model & Proto Changes

No SQL DDL migration is required because `attachment.payload` already stores `storepb.AttachmentPayload` serialized as JSON.

### 4.1 Storage Proto (`proto/store/attachment.proto`)

Add `AttachmentTranscription` and field `4` to `AttachmentPayload`:

```protobuf
enum AttachmentTranscriptionStatus {
  ATTACHMENT_TRANSCRIPTION_STATUS_UNSPECIFIED = 0;
  PENDING = 1;
  COMPLETED = 2;
  FAILED = 3;
}

message AttachmentTranscription {
  AttachmentTranscriptionStatus status = 1;
  string text = 2;
  string error = 3;
  string model = 4;
  int64 updated_ts = 5;
}

message AttachmentPayload {
  oneof payload {
    S3Object s3_object = 1;
  }

  MotionMedia motion_media = 2;
  MediaMetadata media_metadata = 3;
  AttachmentTranscription transcription = 4;
  // ...
}
```

### 4.2 Public API Proto (`proto/api/attachment_service.proto`)

1. Add `AttachmentTranscription` message and field `12` on `Attachment`:

```protobuf
message AttachmentTranscription {
  enum Status {
    STATUS_UNSPECIFIED = 0;
    PENDING = 1;
    COMPLETED = 2;
    FAILED = 3;
  }

  Status status = 1 [(google.api.field_behavior) = OUTPUT_ONLY];
  string text = 2 [(google.api.field_behavior) = OUTPUT_ONLY];
  string error = 3 [(google.api.field_behavior) = OUTPUT_ONLY];
  string model = 4 [(google.api.field_behavior) = OUTPUT_ONLY];
  google.protobuf.Timestamp update_time = 5 [(google.api.field_behavior) = OUTPUT_ONLY];
}
```

On `message Attachment`:
```protobuf
  // Output only. Automatic or user-triggered speech-to-text transcription of an audio attachment.
  AttachmentTranscription transcription = 12 [(google.api.field_behavior) = OUTPUT_ONLY];
```

2. Add RPC on `AttachmentService`:

```protobuf
  // TranscribeAttachment triggers speech-to-text transcription for an existing audio attachment
  // and persists the result on the attachment. Requires uploader, memo manager, or admin permission.
  rpc TranscribeAttachment(TranscribeAttachmentRequest) returns (Attachment) {
    option (google.api.http) = {
      post: "/api/{name=attachments/*}:transcribe"
      body: "*"
    };
    option (google.api.method_signature) = "name";
  }

message TranscribeAttachmentRequest {
  // Required. Format: attachments/{attachment}
  string name = 1 [
    (google.api.field_behavior) = REQUIRED,
    (google.api.resource_reference) = {type: "memos.api/Attachment"}
  ];
}
```

3. Regenerate Go, Connect, OpenAPI, and TypeScript types via `cd proto && buf generate && buf lint`.

---

## 5. Backend Architecture

### 5.1 Eligibility Check
An attachment is eligible for transcription when all hold:
1. `isSupportedTranscriptionContentType(attachment.Type)` is true (e.g. `audio/mpeg`, `audio/mp4`, `audio/x-m4a`, `audio/webm`, `audio/ogg`, `audio/wav`, `audio/flac`, `audio/aac`).
2. `attachment.StorageType != storepb.AttachmentStorageType_EXTERNAL` (stored in local filesystem, database blob, or S3).
3. `attachment.Size > 0 && attachment.Size <= maxTranscriptionAudioSizeBytes` (25 MiB).
4. Instance AI setting has a valid `transcription.provider_id` + `transcription.model` pointing to an existing provider supporting `CapabilityTranscription`.

### 5.2 Reading Stored Attachment Bytes on Server
Extract/reuse a shared storage reader helper (consistent with `server/fileserver/fileserver.go:getAttachmentBlob`) accessible from `server/api`:
- `LOCAL`: Resolve path relative to `s.Profile.Data` (with safe path containment check) and read file.
- `DATABASE` (unspecified): Read `attachment.Blob` via `GetAttachment` with `GetBlob: true`.
- `S3`: Read object via configured S3 client.

### 5.3 Background Transcription Queue (`server/api/attachment_transcription.go`)
- Managed by `APIService` with:
  - Bounded concurrency semaphore: `maxConcurrentTranscriptions = 2` (prevents overloading local ASR / host CPU during bulk uploads).
  - Deduplication set (`inFlight sync.Map` keyed by `attachment.ID`): prevents duplicate concurrent jobs for the same attachment.
  - Lifecycle context derived from server shutdown context, with per-job timeout of `180s` (enough for multi-minute recordings on Qwen3 ASR).
- **Auto-trigger hook**:
  - In `persistAttachment` (covers both `CreateAttachment` and `UploadAttachment` finalize) and `ReplaceAttachment`:
    - If eligible for auto-transcription:
      - Before insert (or immediately on replace), set `Payload.Transcription = { Status: PENDING, UpdatedTs: now }` so the returned `Attachment` immediately reflects `PENDING`.
      - After commit, enqueue `s.enqueueAttachmentTranscription(attachment.ID)`.
  - If not eligible (non-audio, external link, > 25 MiB, or AI transcription not configured): do nothing (`transcription` remains unset).
- **Job execution**:
  1. Re-fetch latest attachment row (if deleted before job starts, exit cleanly).
  2. Read audio bytes from storage.
  3. Resolve current instance AI transcription config and call `s.transcribeAudio(...)`.
  4. Re-fetch latest attachment row (to avoid clobbering concurrent metadata changes such as filename/memo link) and update `Payload.Transcription`:
     - On success: `Status: COMPLETED, Text: strings.TrimSpace(text), Error: "", Model: persisted.Model, UpdatedTs: now`.
     - On failure: `Status: FAILED, Error: conciseUserFacingError, UpdatedTs: now` (keep previous `Text`? No — clear or keep: better to preserve prior `Text` only if re-transcribing? Decision: on failure during **re-transcribe**, keep `Status: FAILED` and store `Error` so user sees the failure clearly, and preserve `Text` if non-empty or show error banner above/below; simplest & clearest: set `Status: FAILED`, `Error: message`, preserve previous `Text` if any so a failed retry never destroys an existing good transcript!).
  5. Persist via `s.Store.UpdateAttachment` (internal call without user policy since job is system-owned).
  6. Broadcast `s.SSEHub.publishMemoChanged()` if `attachment.MemoID != nil`.
- **Startup crash recovery**:
  - On server startup, any attachments left in `PENDING` state from a previous abrupt restart can either be re-enqueued or marked `FAILED` (`"interrupted by server restart"`). Marking stale `PENDING` as `FAILED` on startup is safe, predictable, and avoids unexpected API spend on restart.

### 5.4 Manual / Retry RPC: `TranscribeAttachment`
- Endpoint: `POST /api/attachments/{uid}:transcribe` (Connect: `/memos.api.AttachmentService/TranscribeAttachment`).
- Auth & authorization:
  - Must be authenticated.
  - Caller must be attachment uploader, admin, or have write access to the linked memo (`resolveAttachmentManagement` / existing update authorization pattern).
- Rate limiting:
  - Charges `ratelimit.ScopeTranscribeUser` (same as `AIService.Transcribe`, 20/hour — note: consider whether 20/hour is enough for personal use; keep default or note it in docs).
- Validation:
  - Checks eligibility (supported audio MIME, not external, <= 25 MiB, AI transcription configured); returns clear `InvalidArgument` / `FailedPrecondition` otherwise.
  - If already `PENDING` and in-flight, return current attachment as-is (idempotent).
- Execution mode:
  - Marks `Status = PENDING`, persists, enqueues background job, and returns the updated `Attachment` immediately (fast non-blocking response, avoids HTTP/Nginx timeouts on long audio; frontend shows `识别中…` and updates via SSE / 3s poll).

---

## 6. Frontend Architecture

### 6.1 Component Prop Wiring
Currently `MemoBody.tsx` → `MemoMetadataRows.tsx` → `AttachmentRows` → `AudioAttachmentItem.tsx` only passes `filename`, `sourceUrl`, `mimeType`, `size`.

Update the chain to pass the minimal needed context:
- `MemoBody.tsx` passes `memo` (or `{ memoName, memoContent, canManageMemo }`) into `MemoMetadataRows`.
- `MemoMetadataRows` passes `attachment` object + memo action props into `AttachmentRows`.
- `AudioAttachmentItem` receives:
  - `attachment: Attachment` (gives `name`, `filename`, `type`, `size`, `externalLink`, `transcription`)
  - `sourceUrl: string`
  - `memo?: Memo` (or `memoName`, `memoContent`, `canManageMemo`)
  - `canManageAttachment?: boolean`
  - `canTranscribe?: boolean` (from existing `useInstance()` AI features `profile.aiFeatures.transcription`)

### 6.2 `AudioAttachmentItem.tsx` Redesign
- Replace single-row + modal dialog layout with the inline flomo-style collapsible card:
  - Keep existing `AudioProgressBar` & `toggleAudioPlayback` helpers (reuse cleanly).
  - Add collapsible section (`expanded` defaults to `false`).
  - Handle `PENDING` polling via `useQuery` (`refetchInterval: isPending ? 3000 : false`) or effect calling `attachmentServiceClient.getAttachment`, syncing updated `transcription` state cleanly and invalidating memo queries upon completion.
  - Action handlers:
    - `handleTranscribe`: calls `attachmentServiceClient.transcribeAttachment({ name: attachment.name })`, immediately sets local/optimistic status to `PENDING`, auto-expands card, shows error toast on RPC failure.
    - `handleInsertToMemo`: calls `useUpdateMemo()` appending transcript to `memo.content`, shows success toast.
    - `handleCopy`: `copy(transcript)` + toast `已复制`.
    - Download link: `<a href={sourceUrl} download>`.
- Mobile responsiveness: Ensure top row (`▶`, slider, duration, toggle) fits cleanly on narrow mobile viewports (`375px`) without overflow.

### 6.3 Editor Support (`AttachmentListEditor.tsx` & `EditSession.tsx`)
- Allow `item.isLocal && item.category === "audio"` to trigger `onTranscribeLocalAudio` (calls `transcriptionService.transcribeFile(localFile.file)` and inserts into draft markdown).
- Keep existing `onTranscribeAttachment` for already-saved attachments.

### 6.4 i18n Keys (`web/src/locales/zh-Hans.json` & `en.json`)
Add clean localized strings under `audio-player.*` / `audio-transcription.*`:
- `expand`: `展开` / `Expand`
- `collapse`: `收起` / `Collapse`
- `transcribe`: `识别文字` / `Transcribe`
- `retranscribe`: `重新识别` / `Re-transcribe`
- `transcribing`: `识别中…` / `Transcribing…`
- `transcribing-detail`: `正在识别语音内容…` / `Transcribing audio…`
- `transcribe-failed`: `识别失败` / `Failed`
- `retry`: `重试` / `Retry`
- `insert-to-memo`: `插入正文` / `Insert to memo`
- `inserted-to-memo`: `已插入正文` / `Inserted into memo`
- `copy`: `复制` / `Copy`
- `copied`: `已复制` / `Copied`
- `empty-transcript`: `未检测到语音内容` / `No speech detected`

---

## 7. Edge Cases & Safeguards

1. **Failed re-transcription preserves existing transcript**: If an audio already had a `COMPLETED` transcript and a manual `重新识别` fails (e.g. transient ASR outage), keep the previous `text` alongside `status = FAILED` + `error` so the user does not lose the prior result.
2. **Audio deleted while job is running**: Worker checks attachment existence before writing; if deleted, silently skips.
3. **Concurrent filename/memo update**: Worker re-reads the attachment row right before saving `Payload` and only updates `Payload.Transcription`, never clobbering `Filename`, `MemoID`, or `MediaMetadata`.
4. **Permissions**:
   - Read visibility of `attachment.transcription` follows the exact same read access as the `Attachment` itself.
   - `TranscribeAttachment` requires uploader, memo manager, or admin permission.
   - `插入正文` requires memo edit permission.
5. **Rate limiting**:
   - Automatic background transcription on upload does **not** fail the upload itself if rate-limited or if ASR is unreachable; upload always succeeds, and any ASR error is recorded as `FAILED` on the attachment for later manual retry.
   - Manual `TranscribeAttachment` enforces `ScopeTranscribeUser`.
6. **File size & format limits**:
   - Only supported audio MIME types (`<= 25 MiB`) enter auto-transcription; unsupported types or oversized audio remain playable/downloadable normally without showing error noise.
7. **Backup & Rollback**:
   - Existing `memos_prod.db` requires no schema change; old binary can be kept as `<memos-dir>/memos.bak` for instant rollback.

---

## 8. Implementation & Verification Plan

### Milestones
1. **Proto & Codegen**: Update `proto/store/attachment.proto` and `proto/api/attachment_service.proto`; run `buf generate` and `buf lint`.
2. **Backend Storage & Worker**: Implement attachment byte reader, background transcription queue (`server/api/attachment_transcription.go`), auto-trigger hook in `persistAttachment`, startup stale-`PENDING` cleanup, `TranscribeAttachment` RPC, and store↔proto converter mapping.
3. **Backend Tests**: Unit & service tests covering auto-transcription on upload, `TranscribeAttachment` auth/eligibility/retry, failure preserving prior text, and deletion race safety (`go test -v -race ./server/...`).
4. **Frontend UI**: Redesign `AudioAttachmentItem` as collapsible flomo-style card, wire props through `MemoBody` / `MemoMetadataRows` / `AttachmentListView`, enable `isLocal` audio transcription in `AttachmentListEditor`, add i18n keys (`zh-Hans.json`, `en.json`), and add/update Vitest unit tests (`pnpm lint && pnpm test`).
5. **Build & Deploy**:
   - `cd web && pnpm release`
   - `CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -o build/memos-darwin-amd64 ./cmd/memos`
   - Backup DB & binary, upload new binary, restart the Memos service.
6. **End-to-End Verification on `https://memos.example.com`**:
   - Upload a fresh `.m4a`/`.webm` audio → verify automatic background ASR (`识别中…` → `展开 ∨` → view transcript via Echo DashScope `qwen3-asr-flash`).
   - Verify default collapsed state and memo body remains untouched (Option B).
   - Click `展开` → test `重新识别`, `插入正文`, `复制`, `下载`.
   - Test existing flomo-imported `.m4a` memo → click `识别文字` and confirm transcription works on historical audio too.
