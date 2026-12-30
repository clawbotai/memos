package api

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/pkg/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/usememos/memos/core/access"
	"github.com/usememos/memos/core/memopayload"
	"github.com/usememos/memos/internal/ratelimit"
	apipb "github.com/usememos/memos/proto/gen/api"
	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/provider/ai"
	"github.com/usememos/memos/provider/ai/audiollm"
	"github.com/usememos/memos/store"
)

const (
	maxConcurrentTranscriptions = 2
	transcriptionTimeout        = 240 * time.Second
)

type attachmentTranscriptions struct {
	once     sync.Once
	ctx      context.Context
	cancel   context.CancelFunc
	slots    chan struct{}
	inFlight sync.Map // attachment ID -> pending transcription, replaced when the audio changes
	jobs     sync.WaitGroup
}

func (q *attachmentTranscriptions) init(ctx context.Context) {
	q.once.Do(func() {
		q.ctx, q.cancel = context.WithCancel(ctx)
		q.slots = make(chan struct{}, maxConcurrentTranscriptions)
	})
}

// StartAttachmentTranscriptions retires interrupted jobs before accepting new uploads.
// Errors on individual records are logged and isolated so startup is never blocked.
func (s *APIService) StartAttachmentTranscriptions(ctx context.Context) error {
	s.transcriptions.init(ctx)
	const pageSize = 200
	limit := pageSize
	for offset := 0; ; offset += pageSize {
		off := offset
		attachments, err := s.Store.ListAttachments(ctx, &store.FindAttachment{
			Filters: []string{`mime_type.contains("audio/")`},
			Limit:   &limit,
			Offset:  &off,
		})
		if err != nil {
			slog.Warn("failed to scan audio attachments during transcription recovery", "offset", offset, "error", err)
			return nil
		}
		for _, a := range attachments {
			tr := a.Payload.GetTranscription()
			if tr.GetStatus() != storepb.AttachmentTranscriptionStatus_PENDING {
				continue
			}
			tr.Status = storepb.AttachmentTranscriptionStatus_FAILED
			tr.Error = "interrupted by server restart"
			tr.UpdatedTs = time.Now().Unix()
			if err := s.Store.UpdateAttachment(ctx, &store.UpdateAttachment{ID: a.ID, Payload: a.Payload}); err != nil {
				slog.Warn("failed to mark interrupted transcription", "attachment_id", a.ID, "error", err)
			}
		}
		if len(attachments) < pageSize {
			break
		}
	}
	return nil
}

// CloseAttachmentTranscriptions cancels queued and running work before the store closes.
func (s *APIService) CloseAttachmentTranscriptions() {
	q := &s.transcriptions
	if q.cancel != nil {
		q.cancel()
		q.jobs.Wait()
	}
}

func validateTranscriptionAudio(a *store.Attachment) error {
	if a.StorageType == storepb.AttachmentStorageType_EXTERNAL {
		return status.Errorf(codes.InvalidArgument, "external attachments cannot be transcribed")
	}
	if !strings.HasPrefix(strings.ToLower(a.Type), "audio/") || !isSupportedTranscriptionContentType(a.Type) {
		return status.Errorf(codes.InvalidArgument, "unsupported audio type")
	}
	if a.Size <= 0 || a.Size > maxTranscriptionAudioSizeBytes {
		return status.Errorf(codes.InvalidArgument, "audio must be non-empty and at most 25 MiB")
	}
	return nil
}

func (s *APIService) prepareAutomaticTranscription(ctx context.Context, a *store.Attachment) {
	if validateTranscriptionAudio(a) != nil {
		return
	}
	if _, _, err := s.transcriptionConfig(ctx); err != nil {
		if status.Code(err) == codes.Internal {
			slog.Error("failed to check transcription settings", "error", err)
		}
		return
	}
	tr := &storepb.AttachmentTranscription{Status: storepb.AttachmentTranscriptionStatus_PENDING, UpdatedTs: time.Now().Unix()}
	if err := s.throttleAndCharge(ratelimit.ScopeTranscribeUser, userKey(a.CreatorID), 1); err != nil {
		tr.Status = storepb.AttachmentTranscriptionStatus_FAILED
		tr.Error = "transcription rate limit exceeded"
	}
	a.Payload = ensureAttachmentPayload(a.Payload)
	a.Payload.Transcription = tr
}

// TranscribeAttachment schedules a stored recording and returns without waiting for recognition.
func (s *APIService) TranscribeAttachment(ctx context.Context, req *apipb.TranscribeAttachmentRequest) (*apipb.Attachment, error) {
	user, err := s.fetchCurrentUser(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get current user: %v", err)
	}
	if user == nil {
		return nil, status.Errorf(codes.Unauthenticated, "user not authenticated")
	}
	uid, err := ExtractAttachmentUIDFromName(req.Name)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid attachment id: %v", err)
	}
	release := s.attachmentReplaces.lock(uid)
	defer release()
	a, err := s.Store.GetAttachment(ctx, &store.FindAttachment{UID: &uid})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get attachment: %v", err)
	}
	if a == nil {
		return nil, status.Errorf(codes.NotFound, "attachment not found")
	}
	if a.MemoID != nil {
		memo, err := s.Store.GetMemo(ctx, &store.FindMemo{ID: a.MemoID})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to get memo: %v", err)
		}
		if !access.CanManageAttachment(user, a) && !access.CanManageMemo(user, memo) {
			return nil, status.Errorf(codes.PermissionDenied, "permission denied")
		}
		if err := s.requireAssignedMemoWritable(ctx, memo, user); err != nil {
			return nil, err
		}
	} else if !access.CanManageAttachment(user, a) {
		return nil, status.Errorf(codes.PermissionDenied, "permission denied")
	}
	if err := validateTranscriptionAudio(a); err != nil {
		return nil, err
	}
	previous := a.Payload.GetTranscription()
	if _, running := s.transcriptions.inFlight.Load(a.ID); running && previous.GetStatus() == storepb.AttachmentTranscriptionStatus_PENDING {
		return convertAttachmentFromStore(a), nil
	}
	if _, _, err := s.transcriptionConfig(ctx); err != nil {
		return nil, err
	}
	if err := s.throttleAndCharge(ratelimit.ScopeTranscribeUser, userKey(user.ID), 1); err != nil {
		return nil, err
	}
	a.Payload = ensureAttachmentPayload(a.Payload)
	if previous == nil {
		previous = &storepb.AttachmentTranscription{}
	}
	previous.Status = storepb.AttachmentTranscriptionStatus_PENDING
	previous.Error = ""
	previous.UpdatedTs = time.Now().Unix()
	a.Payload.Transcription = previous
	if err := s.Store.UpdateAttachment(ctx, &store.UpdateAttachment{
		ID:      a.ID,
		Payload: a.Payload,
		Policy:  memoWritePolicy(user.ID, false),
	}); err != nil {
		return nil, mapMemoWriteError(err, "failed to schedule transcription")
	}
	s.enqueueAttachmentTranscription(a.ID, uid, a.Payload.Transcription)
	if a.MemoID != nil {
		s.SSEHub.publishMemoChanged()
	}
	return convertAttachmentFromStore(a), nil
}

// Callers hold the replacement lock through commit and enqueue. A replacement
// hands the next recording to the same worker, discarding the old result.
func (s *APIService) enqueueAttachmentTranscription(id int32, uid string, pending *storepb.AttachmentTranscription) {
	if pending.GetStatus() != storepb.AttachmentTranscriptionStatus_PENDING {
		return
	}
	q := &s.transcriptions
	q.init(context.Background()) // Direct service callers have no HTTP server.
	if _, running := q.inFlight.Swap(id, pending); running {
		return
	}
	q.jobs.Go(func() {
		select {
		case q.slots <- struct{}{}:
			defer func() { <-q.slots }()
		case <-q.ctx.Done():
			q.inFlight.Delete(id)
			return
		}
		for q.ctx.Err() == nil {
			current, _ := q.inFlight.Load(id)
			ctx, cancel := context.WithTimeout(q.ctx, transcriptionTimeout)
			result := s.recognizeAttachment(ctx, id, current)
			cancel()
			release := s.attachmentReplaces.lock(uid)
			if !q.inFlight.CompareAndDelete(id, current) {
				release()
				continue
			}
			if result != nil && q.ctx.Err() == nil {
				if err := s.finishTranscription(q.ctx, id, result); err != nil {
					slog.Error("failed to save transcription", "attachment", uid, "error", err)
				}
			}
			release()
			return
		}
		q.inFlight.Delete(id)
	})
}

func (s *APIService) recognizeAttachment(ctx context.Context, id int32, current any) *storepb.AttachmentTranscription {
	a, err := s.Store.GetAttachment(ctx, &store.FindAttachment{ID: &id, GetBlob: true})
	if err != nil {
		slog.Error("failed to load audio attachment", "id", id, "error", err)
		return &storepb.AttachmentTranscription{Error: "could not load audio attachment"}
	}
	if a == nil || a.Payload.GetTranscription().GetStatus() != storepb.AttachmentTranscriptionStatus_PENDING {
		return nil
	}
	if latest, _ := s.transcriptions.inFlight.Load(id); latest != current {
		return nil
	}
	content, err := s.readTranscriptionAudio(ctx, a)
	if err != nil {
		slog.Warn("failed to read audio attachment", "id", id, "error", err)
		return &storepb.AttachmentTranscription{Error: "could not read audio attachment"}
	}
	provider, config, err := s.transcriptionConfig(ctx)
	if err != nil {
		slog.Warn("failed to resolve transcription provider", "error", err)
		return &storepb.AttachmentTranscription{Error: "transcription is not configured"}
	}
	res, err := s.transcribeAudioWithTimeout(ctx, provider, config, content, a.Filename, a.Type, transcriptionTimeout)
	if err != nil {
		if errors.Is(err, audiollm.ErrUnsupportedAudio) {
			return &storepb.AttachmentTranscription{Error: "audio format or size is not supported by the transcription provider"}
		}
		failure := ai.ClassifyFailure(err)
		logAIFailure("transcribe", provider, config.Model, failure)
		return &storepb.AttachmentTranscription{Error: aiFailureResponses[failure.Kind].message}
	}
	return &storepb.AttachmentTranscription{
		Status: storepb.AttachmentTranscriptionStatus_COMPLETED,
		Text:   strings.TrimSpace(res.Text), Model: config.Model,
		Summary: strings.TrimSpace(res.Summary), Provider: strings.TrimSpace(res.Provider),
	}
}

func (s *APIService) readTranscriptionAudio(ctx context.Context, a *store.Attachment) ([]byte, error) {
	var reader io.ReadCloser
	var err error
	if a.StorageType == storepb.AttachmentStorageType_LOCAL {
		name := filepath.FromSlash(a.Reference)
		if filepath.IsAbs(name) {
			name, err = filepath.Rel(s.Profile.Data, name)
			if err != nil {
				return nil, errors.Wrap(err, "resolve audio path")
			}
		}
		reader, err = os.OpenInRoot(s.Profile.Data, name)
	} else {
		reader, err = s.openAttachmentContent(ctx, a)
	}
	if err != nil {
		return nil, errors.Wrap(err, "open audio")
	}
	defer reader.Close()
	content, err := io.ReadAll(io.LimitReader(&attachmentContextReader{ctx: ctx, reader: reader}, maxTranscriptionAudioSizeBytes+1))
	if err != nil {
		return nil, errors.Wrap(err, "read audio")
	}
	if len(content) == 0 || len(content) > maxTranscriptionAudioSizeBytes {
		return nil, errors.New("invalid stored audio size")
	}
	return content, nil
}

func (s *APIService) finishTranscription(ctx context.Context, id int32, result *storepb.AttachmentTranscription) error {
	a, err := s.Store.GetAttachment(ctx, &store.FindAttachment{ID: &id})
	if err != nil {
		return errors.Wrap(err, "reload attachment")
	}
	if a == nil || a.Payload.GetTranscription().GetStatus() != storepb.AttachmentTranscriptionStatus_PENDING {
		return nil
	}
	previous := a.Payload.Transcription
	if result.Status == storepb.AttachmentTranscriptionStatus_COMPLETED {
		result.SummaryAppliedMemoId = previous.SummaryAppliedMemoId
	} else {
		previous.Status = storepb.AttachmentTranscriptionStatus_FAILED
		previous.Error = result.Error
		result = previous
	}
	result.UpdatedTs = time.Now().Unix()
	a.Payload.Transcription = result
	if err := s.Store.UpdateAttachment(ctx, &store.UpdateAttachment{ID: id, Payload: a.Payload}); err != nil {
		// Keep the last successful result if the new one could not be saved.
		previous.Status = storepb.AttachmentTranscriptionStatus_FAILED
		previous.Error = "failed to save transcription result"
		previous.UpdatedTs = time.Now().Unix()
		a.Payload.Transcription = previous
		if fallbackErr := s.Store.UpdateAttachment(ctx, &store.UpdateAttachment{ID: id, Payload: a.Payload}); fallbackErr != nil {
			slog.Warn("failed to record fallback transcription failure", "attachment_id", id, "error", fallbackErr)
		} else if a.MemoID != nil {
			s.SSEHub.publishMemoChanged()
		}
		return errors.Wrap(err, "update transcription")
	}
	if a.MemoID != nil {
		if result.Status == storepb.AttachmentTranscriptionStatus_COMPLETED && result.Summary != "" && result.SummaryAppliedMemoId == 0 {
			applied, err := s.tryApplyTranscriptionSummaryToMemo(ctx, id, *a.MemoID)
			if err != nil {
				slog.Warn("failed to apply transcription summary", "attachment_id", id, "error", err)
			}
			if applied {
				return nil
			}
		}
		s.SSEHub.publishMemoChanged()
	}
	return nil
}

func isMemoBodyEffectivelyEmpty(content string) bool {
	for line := range strings.SplitSeq(content, "\n") {
		for token := range strings.FieldsSeq(line) {
			tag, ok := strings.CutPrefix(token, "#")
			if !ok || tag == "" {
				return false
			}
			for _, r := range tag {
				if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '/') {
					return false
				}
			}
		}
	}
	return true
}

// Binding may commit while a worker is saving a result for an unbound upload.
// Wait for that save, then check the current status even if preparation saw PENDING.
// The return value tells CreateMemo to refresh its pre-fill snapshot.
func (s *APIService) applyBoundTranscriptionSummaries(ctx context.Context, memoID int32, attachments []*store.Attachment) bool {
	refresh := false
	for _, a := range attachments {
		if !strings.HasPrefix(strings.ToLower(a.Type), "audio/") {
			continue
		}
		release := s.attachmentReplaces.lock(a.UID)
		applied, err := s.tryApplyTranscriptionSummaryToMemo(ctx, a.ID, memoID)
		release()
		if err != nil {
			slog.Warn("failed to apply bound transcription summary", "attachment_id", a.ID, "error", err)
		}
		refresh = refresh || applied
	}
	return refresh
}

// Callers hold the attachment lock through the marker write. Take the memo
// lock second so sibling recordings and user edits cannot race the body check.
func (s *APIService) tryApplyTranscriptionSummaryToMemo(ctx context.Context, attachmentID, memoID int32) (bool, error) {
	defer s.memoWrites.lock(memoID)()
	a, err := s.Store.GetAttachment(ctx, &store.FindAttachment{ID: &attachmentID})
	if err != nil {
		return false, errors.Wrap(err, "reload summary attachment")
	}
	if a == nil || a.MemoID == nil || *a.MemoID != memoID {
		return false, nil
	}
	tr := a.Payload.GetTranscription()
	if tr.GetStatus() != storepb.AttachmentTranscriptionStatus_COMPLETED || strings.TrimSpace(tr.Summary) == "" {
		return false, nil
	}
	if tr.SummaryAppliedMemoId != 0 {
		return tr.SummaryAppliedMemoId == memoID, nil
	}
	memo, err := s.Store.GetMemo(ctx, &store.FindMemo{ID: &memoID})
	if err != nil {
		return false, errors.Wrap(err, "reload summary memo")
	}
	if memo == nil || !isMemoBodyEffectivelyEmpty(memo.Content) {
		return false, nil
	}
	if strings.TrimSpace(memo.Content) == "" {
		memo.Content = tr.Summary
	} else {
		memo.Content = strings.TrimRight(memo.Content, " \t\r\n") + "\n\n" + tr.Summary
	}
	if err := s.checkMemoContentQuota(ctx, memo.CreatorID, memo.Content); err != nil {
		return false, err
	}
	if err := memopayload.RebuildMemoPayload(ctx, memo, s.MarkdownService); err != nil {
		return false, errors.Wrap(err, "rebuild summary memo payload")
	}
	now := time.Now().Unix()
	if err := s.Store.UpdateMemo(ctx, &store.UpdateMemo{
		ID: memoID, Content: &memo.Content, Payload: memo.Payload, UpdatedTs: &now,
		Policy: memoWritePolicy(memo.CreatorID, false),
	}); err != nil {
		return false, errors.Wrap(err, "save summary memo")
	}
	defer s.SSEHub.publishMemoChanged()
	tr.SummaryAppliedMemoId = memoID
	if err := s.Store.UpdateAttachment(ctx, &store.UpdateAttachment{ID: attachmentID, Payload: a.Payload}); err != nil {
		return true, errors.Wrap(err, "mark transcription summary applied")
	}
	return true, nil
}
