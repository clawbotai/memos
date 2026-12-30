package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/usememos/memos/internal/ratelimit"
	apipb "github.com/usememos/memos/proto/gen/api"
	"github.com/usememos/memos/proto/gen/api/apiconnect"
	storepb "github.com/usememos/memos/proto/gen/store"
	"github.com/usememos/memos/server/auth"
	"github.com/usememos/memos/store"
)

func configureAttachmentASR(t *testing.T, svc *APIService, handler http.HandlerFunc) {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	t.Cleanup(svc.CloseAttachmentTranscriptions)
	_, err := svc.Store.UpsertInstanceSetting(t.Context(), &storepb.InstanceSetting{
		Key: storepb.InstanceSettingKey_AI,
		Value: &storepb.InstanceSetting_AiSetting{AiSetting: &storepb.InstanceAISetting{
			Providers:     []*storepb.AIProviderConfig{{Id: "speech", Title: "Speech", Type: storepb.AIProviderType_OPENAI, Endpoint: upstream.URL, ApiKey: "sk-test"}},
			Transcription: &storepb.TranscriptionConfig{ProviderId: "speech", Model: "whisper-1"},
		}},
	})
	require.NoError(t, err)
}

func TestAttachmentTranscriptionUploadAndRetry(t *testing.T) {
	svc, ctx := newUploadTestService(t)
	memo, err := svc.CreateMemo(ctx, &apipb.CreateMemoRequest{Memo: &apipb.Memo{Content: "original", Visibility: apipb.Visibility_PRIVATE}})
	require.NoError(t, err)
	var calls atomic.Int32
	started := make(chan string, 1)
	resume := make(chan struct{})
	configureAttachmentASR(t, svc, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			http.Error(w, "private provider details", http.StatusBadRequest)
			return
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil {
			t.Error(err)
			return
		}
		started <- string(data)
		select {
		case <-resume:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]string{"text": "  spoken words  "}); err != nil {
			t.Error(err)
		}
	})
	client := svc.SSEHub.Subscribe()
	defer svc.SSEHub.Unsubscribe(client)
	a, err := svc.CreateAttachment(ctx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
		Filename: "voice.wav", Type: "audio/wav", Content: []byte("recording"), Memo: &memo.Name,
	}})
	require.NoError(t, err)
	require.Equal(t, apipb.AttachmentTranscription_PENDING, a.GetTranscription().GetStatus())
	requireMemoChanged(t, client.events)
	select {
	case data := <-started:
		require.Equal(t, "recording", data)
	case <-time.After(5 * time.Second):
		t.Fatal("no audio received")
	}
	req := &apipb.TranscribeAttachmentRequest{Name: a.Name}
	duplicate, err := svc.TranscribeAttachment(ctx, req)
	require.NoError(t, err)
	require.Equal(t, apipb.AttachmentTranscription_PENDING, duplicate.GetTranscription().GetStatus())
	_, err = svc.UpdateAttachment(ctx, &apipb.UpdateAttachmentRequest{
		Attachment: &apipb.Attachment{Name: a.Name, Filename: "renamed.wav"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"filename"}},
	})
	require.NoError(t, err)
	requireMemoChanged(t, client.events)
	close(resume)
	svc.transcriptions.jobs.Wait()
	requireMemoChanged(t, client.events)
	require.EqualValues(t, 1, calls.Load())
	saved, err := svc.GetMemo(ctx, &apipb.GetMemoRequest{Name: memo.Name})
	require.NoError(t, err)
	require.Equal(t, "original", saved.Content)
	require.Len(t, saved.Attachments, 1)
	require.Equal(t, "renamed.wav", saved.Attachments[0].Filename)
	tr := saved.Attachments[0].Transcription
	require.Equal(t, apipb.AttachmentTranscription_COMPLETED, tr.GetStatus())
	require.Equal(t, "spoken words", tr.Text)
	require.Equal(t, "whisper-1", tr.Model)
	require.NotNil(t, tr.UpdateTime)

	retry, err := svc.TranscribeAttachment(ctx, req)
	require.NoError(t, err)
	require.Equal(t, tr.Text, retry.Transcription.Text)
	requireMemoChanged(t, client.events)
	svc.transcriptions.jobs.Wait()
	requireMemoChanged(t, client.events)
	failed, err := svc.GetAttachment(ctx, &apipb.GetAttachmentRequest{Name: a.Name})
	require.NoError(t, err)
	require.Equal(t, apipb.AttachmentTranscription_FAILED, failed.Transcription.Status)
	require.NotEmpty(t, failed.Transcription.Error)
	require.NotContains(t, failed.Transcription.Error, "private provider details")
	require.Equal(t, tr.Text, failed.Transcription.Text)
}

func TestTranscribeAttachmentAccessAndLimit(t *testing.T) {
	svc, ctx := newUploadTestService(t)
	audio := &apipb.Attachment{Filename: "voice.wav", Type: "audio/wav", Content: []byte("RIFF")}
	a, err := svc.CreateAttachment(ctx, &apipb.CreateAttachmentRequest{Attachment: audio})
	require.NoError(t, err)
	require.Nil(t, a.Transcription)
	req := &apipb.TranscribeAttachmentRequest{Name: a.Name}
	_, err = svc.TranscribeAttachment(context.Background(), req)
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	other := createSpaceTestUser(ctx, t, svc, "other", store.RoleUser)
	otherCtx := userCtx(ctx, other.ID)
	_, err = svc.TranscribeAttachment(otherCtx, req)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = svc.TranscribeAttachment(ctx, req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	admin := createSpaceTestUser(ctx, t, svc, "admin-asr", store.RoleAdmin)
	_, err = svc.TranscribeAttachment(userCtx(ctx, admin.ID), req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	memo, err := svc.CreateMemo(otherCtx, &apipb.CreateMemoRequest{Memo: &apipb.Memo{Content: "manager", Visibility: apipb.Visibility_PRIVATE}})
	require.NoError(t, err)
	uid, err := ExtractMemoUIDFromName(memo.Name)
	require.NoError(t, err)
	row, err := svc.Store.GetMemo(ctx, &store.FindMemo{UID: &uid})
	require.NoError(t, err)
	audioUID, err := ExtractAttachmentUIDFromName(a.Name)
	require.NoError(t, err)
	stored, err := svc.Store.GetAttachment(ctx, &store.FindAttachment{UID: &audioUID})
	require.NoError(t, err)
	require.NoError(t, svc.Store.UpdateAttachment(ctx, &store.UpdateAttachment{ID: stored.ID, MemoID: &row.ID}))
	_, err = svc.TranscribeAttachment(otherCtx, req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	configureAttachmentASR(t, svc, func(http.ResponseWriter, *http.Request) { t.Error("rate-limited request reached provider") })
	svc.RateLimiter = ratelimit.NewMemoryLimiter(ratelimit.Policy{ratelimit.ScopeTranscribeUser: {Limit: 1, Window: time.Hour}})
	svc.RateLimiter.Hit(ratelimit.ScopeTranscribeUser, userKey(stored.CreatorID), 1)
	_, err = svc.TranscribeAttachment(ctx, req)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	limited, err := svc.CreateAttachment(ctx, &apipb.CreateAttachmentRequest{Attachment: audio})
	require.NoError(t, err)
	require.Equal(t, apipb.AttachmentTranscription_FAILED, limited.GetTranscription().GetStatus())
}

func TestAttachmentTranscriptionEligibilityAndLocalRoot(t *testing.T) {
	require.NoError(t, validateTranscriptionAudio(&store.Attachment{Type: "audio/x-m4a", Size: 25 << 20}))
	for _, a := range []*store.Attachment{
		{Type: "audio/wav", Size: 0}, {Type: "audio/webm", Size: 25<<20 + 1},
		{Type: "video/mp4", Size: 1}, {Type: "audio/unknown", Size: 1},
		{Type: "audio/mpeg", Size: 1, StorageType: storepb.AttachmentStorageType_EXTERNAL},
	} {
		require.Equal(t, codes.InvalidArgument, status.Code(validateTranscriptionAudio(a)))
	}
	svc := newIntegrationService(t)
	a := &store.Attachment{StorageType: storepb.AttachmentStorageType_LOCAL, Reference: filepath.Join(svc.Profile.Data, "test.wav")}
	require.NoError(t, os.WriteFile(a.Reference, []byte("RIFF"), 0o600))
	data, err := svc.readTranscriptionAudio(t.Context(), a)
	require.NoError(t, err)
	require.Equal(t, "RIFF", string(data))
	target := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.WriteFile(target, []byte("outside"), 0o600))
	require.NoError(t, os.Symlink(target, filepath.Join(svc.Profile.Data, "link")))
	a.Reference = "link"
	_, err = svc.readTranscriptionAudio(t.Context(), a)
	require.Error(t, err)
}

func TestAttachmentTranscriptionReplaceAndDelete(t *testing.T) {
	svc, ctx := newUploadTestService(t)
	started := make(chan struct{}, 3)
	resume := make(chan struct{})
	var calls atomic.Int32
	var seenMu sync.Mutex
	var seenLabels []string
	configureAttachmentASR(t, svc, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			t.Error(readErr)
			return
		}
		label := "unknown"
		switch {
		case strings.Contains(string(body), "RIFF-old"):
			label = "old"
		case strings.Contains(string(body), "RIFF-del"):
			label = "deleted"
		case strings.Contains(string(body), "RIFF-new"):
			label = "replacement"
		}
		seenMu.Lock()
		seenLabels = append(seenLabels, label)
		seenMu.Unlock()
		started <- struct{}{}
		select {
		case <-resume:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]string{"text": label}); err != nil {
			t.Error(err)
		}
	})
	upload := func(replace string, payload []byte) string {
		t.Helper()
		spec := uploadSpec("recording.wav", int64(len(payload)))
		spec.Spec.Attachment.Type = "audio/wav"
		spec.Spec.ReplaceAttachment = replace
		resp, err := svc.UploadAttachment(ctx, &apipb.UploadAttachmentRequest{Upload: spec, Data: payload, FinishWrite: true})
		require.NoError(t, err)
		require.Equal(t, apipb.AttachmentTranscription_PENDING, resp.Attachment.GetTranscription().GetStatus())
		return resp.Attachment.Name
	}
	first := upload("", []byte("RIFF-old"))
	second := upload("", []byte("RIFF-del"))
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("expected two active jobs")
		}
	}
	require.Equal(t, first, upload(first, []byte("RIFF-new")))
	_, err := svc.DeleteAttachment(ctx, &apipb.DeleteAttachmentRequest{Name: second})
	require.NoError(t, err)
	close(resume)
	svc.transcriptions.jobs.Wait()
	require.EqualValues(t, 3, calls.Load())
	seenMu.Lock()
	require.ElementsMatch(t, []string{"old", "deleted", "replacement"}, seenLabels)
	seenMu.Unlock()
	a, err := svc.GetAttachment(ctx, &apipb.GetAttachmentRequest{Name: first})
	require.NoError(t, err)
	require.Equal(t, "replacement", a.GetTranscription().GetText())
	_, err = svc.GetAttachment(ctx, &apipb.GetAttachmentRequest{Name: second})
	require.Equal(t, codes.NotFound, status.Code(err))
}

func TestAttachmentTranscriptionRestart(t *testing.T) {
	svc, ctx := newUploadTestService(t)
	user, err := svc.fetchCurrentUser(ctx)
	require.NoError(t, err)
	a, err := svc.Store.CreateAttachment(ctx, &store.Attachment{
		UID: "interrupted", CreatorID: user.ID, Type: "audio/mpeg", Filename: "voice.mp3", Size: 1,
		Payload: &storepb.AttachmentPayload{Transcription: &storepb.AttachmentTranscription{Status: storepb.AttachmentTranscriptionStatus_PENDING, Text: "prior"}},
	})
	require.NoError(t, err)
	require.NoError(t, svc.StartAttachmentTranscriptions(t.Context()))
	t.Cleanup(svc.CloseAttachmentTranscriptions)
	got, err := svc.Store.GetAttachment(ctx, &store.FindAttachment{ID: &a.ID})
	require.NoError(t, err)
	require.Equal(t, storepb.AttachmentTranscriptionStatus_FAILED, got.Payload.Transcription.Status)
	require.Equal(t, "interrupted by server restart", got.Payload.Transcription.Error)
	require.Equal(t, "prior", got.Payload.Transcription.Text)
}

func TestTranscriptionTransportsAndShutdown(t *testing.T) {
	svc, ctx := newUploadTestService(t)
	lifecycle, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, svc.StartAttachmentTranscriptions(lifecycle))
	user, err := svc.fetchCurrentUser(ctx)
	require.NoError(t, err)
	token, _, err := auth.GenerateAccessTokenV2(user.ID, user.Username, string(user.Role), string(user.RowStatus), user.PasswordHash, []byte(svc.Secret))
	require.NoError(t, err)
	handler, err := svc.NewHandler(lifecycle)
	require.NoError(t, err)

	var names []string
	for range 3 {
		a, err := svc.CreateAttachment(ctx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
			Filename: "voice.wav", Type: "audio/wav", Content: []byte("RIFF"),
		}})
		require.NoError(t, err)
		names = append(names, a.Name)
	}
	started := make(chan struct{}, len(names))
	configureAttachmentASR(t, svc, func(_ http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("provider request survived shutdown")
		}
	})
	for i, name := range names {
		path := "/api/" + name + ":transcribe"
		if i == 1 {
			path = apiconnect.AttachmentServiceTranscribeAttachmentProcedure
		}
		data, err := protojson.Marshal(&apipb.TranscribeAttachmentRequest{Name: name})
		require.NoError(t, err)
		for _, signedIn := range []bool{false, true} {
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
			req.Header.Set("Content-Type", "application/json")
			if signedIn {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if !signedIn {
				require.Equal(t, http.StatusUnauthorized, rec.Code)
				continue
			}
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var response apipb.Attachment
			require.NoError(t, protojson.Unmarshal(rec.Body.Bytes(), &response))
			require.Equal(t, apipb.AttachmentTranscription_PENDING, response.GetTranscription().GetStatus())
		}
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("workers did not start")
		}
	}
	require.Equal(t, 2, cap(svc.transcriptions.slots))
	cancel()
	svc.transcriptions.jobs.Wait()
	require.Empty(t, started, "queued recording must not reach the provider")
}

func TestIsMemoBodyEffectivelyEmpty(t *testing.T) {
	for _, tc := range []struct {
		content string
		empty   bool
	}{
		{"", true},
		{" \t\n\r\n", true},
		{"#通勤复盘", true},
		{"#工作/复盘 #语音\n\n", true},
		{"  #one\t#two\r\n\n #three ", true},
		{"# 会议标题", false},
		{"# Title", false},
		{"## Title", false},
		{"#", false},
		{"#one#two", false},
		{"#通勤复盘\n\n自己写的内容", false},
		{"#工作 notes", false},
	} {
		require.Equal(t, tc.empty, isMemoBodyEffectivelyEmpty(tc.content), "content %q", tc.content)
	}
}

func TestAttachmentTranscriptionSummary(t *testing.T) {
	const summary = "会议纪要 #决议"
	for _, tc := range []struct {
		name, content, want string
	}{
		{"empty", "", summary},
		{"whitespace", "  \n", summary},
		{"tags", "#通勤复盘", "#通勤复盘\n\n" + summary},
		{"nested", "#工作/复盘 #语音 \t\r\n", "#工作/复盘 #语音\n\n" + summary},
		{"heading", "# 会议标题", "# 会议标题"},
		{"tag_with_cjk_punctuation", "#工作，明天提交报告", "#工作，明天提交报告"},
		{"body", "#通勤复盘\n\n自己写的内容", "#通勤复盘\n\n自己写的内容"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, ctx := newUploadTestService(t)
			configureAttachmentASR(t, svc, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(map[string]string{"text": "原文", "summary": summary, "provider": "getnote"}); err != nil {
					t.Error(err)
				}
			})
			memo, err := svc.CreateMemo(ctx, &apipb.CreateMemoRequest{Memo: &apipb.Memo{Content: tc.content, Visibility: apipb.Visibility_PRIVATE}})
			require.NoError(t, err)
			_, err = svc.CreateAttachment(ctx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
				Filename: "voice.wav", Type: "audio/wav", Content: []byte("RIFF"), Memo: &memo.Name,
			}})
			require.NoError(t, err)
			svc.transcriptions.jobs.Wait()
			saved, err := svc.GetMemo(ctx, &apipb.GetMemoRequest{Name: memo.Name})
			require.NoError(t, err)
			require.Equal(t, tc.want, saved.Content)
			require.Len(t, saved.Attachments, 1)
			tr := saved.Attachments[0].Transcription
			require.Equal(t, apipb.AttachmentTranscription_COMPLETED, tr.GetStatus())
			require.Equal(t, "原文", tr.Text)
			require.Equal(t, summary, tr.Summary)
			require.Equal(t, "getnote", tr.Provider)
			if tc.want != tc.content {
				require.Contains(t, saved.Tags, "决议")
				require.Subset(t, saved.Tags, memo.Tags)
			} else {
				require.Equal(t, memo.Tags, saved.Tags)
			}
		})
	}
}

func TestAttachmentTranscriptionSummaryBeforeBinding(t *testing.T) {
	for _, bind := range []string{"CreateMemo", "SetMemoAttachments"} {
		t.Run(bind, func(t *testing.T) {
			svc, ctx := newUploadTestService(t)
			var calls atomic.Int32
			configureAttachmentASR(t, svc, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch calls.Add(1) {
				case 1:
					_, _ = io.WriteString(w, `{"text":"原文","summary":"首次总结","provider":"getnote"}`)
				case 2:
					_, _ = io.WriteString(w, `{"text":"新原文","summary":"新总结","provider":"other"}`)
				default:
					http.Error(w, "failed", http.StatusBadRequest)
				}
			})
			a, err := svc.CreateAttachment(ctx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
				Filename: "voice.wav", Type: "audio/wav", Content: []byte("RIFF"),
			}})
			require.NoError(t, err)
			svc.transcriptions.jobs.Wait()
			input := &apipb.Memo{Content: "#通勤复盘", Visibility: apipb.Visibility_PRIVATE}
			if bind == "CreateMemo" {
				input.Attachments = []*apipb.Attachment{a}
			}
			memo, err := svc.CreateMemo(ctx, &apipb.CreateMemoRequest{Memo: input})
			require.NoError(t, err)
			set := &apipb.SetMemoAttachmentsRequest{Name: memo.Name, Attachments: []*apipb.Attachment{a}}
			if bind == "SetMemoAttachments" {
				_, err = svc.SetMemoAttachments(ctx, set)
				require.NoError(t, err)
				memo, err = svc.GetMemo(ctx, &apipb.GetMemoRequest{Name: memo.Name})
				require.NoError(t, err)
			}
			require.Equal(t, "#通勤复盘\n\n首次总结", memo.Content)
			require.Contains(t, memo.Tags, "通勤复盘")

			// Deliberately restore a tag-only body. Only the marker can prevent reapplication now.
			_, err = svc.UpdateMemo(ctx, &apipb.UpdateMemoRequest{
				Memo:       &apipb.Memo{Name: memo.Name, Content: "#保留"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"content"}},
			})
			require.NoError(t, err)
			_, err = svc.SetMemoAttachments(ctx, set)
			require.NoError(t, err)
			uid, err := ExtractAttachmentUIDFromName(a.Name)
			require.NoError(t, err)
			for _, want := range []storepb.AttachmentTranscriptionStatus{storepb.AttachmentTranscriptionStatus_COMPLETED, storepb.AttachmentTranscriptionStatus_FAILED} {
				_, err = svc.TranscribeAttachment(ctx, &apipb.TranscribeAttachmentRequest{Name: a.Name})
				require.NoError(t, err)
				svc.transcriptions.jobs.Wait()
				saved, err := svc.Store.GetAttachment(ctx, &store.FindAttachment{UID: &uid})
				require.NoError(t, err)
				tr := saved.Payload.Transcription
				require.Equal(t, want, tr.Status)
				require.Equal(t, *saved.MemoID, tr.SummaryAppliedMemoId)
				require.Equal(t, "新原文", tr.Text)
				require.Equal(t, "新总结", tr.Summary)
				require.Equal(t, "other", tr.Provider)
				require.Equal(t, "whisper-1", tr.Model)
				current, err := svc.GetMemo(ctx, &apipb.GetMemoRequest{Name: memo.Name})
				require.NoError(t, err)
				require.Equal(t, "#保留", current.Content)
			}
		})
	}
}

func TestConcurrentAttachmentTranscriptionSummaries(t *testing.T) {
	svc, ctx := newUploadTestService(t)
	memo, err := svc.CreateMemo(ctx, &apipb.CreateMemoRequest{Memo: &apipb.Memo{Content: "#tag", Visibility: apipb.Visibility_PRIVATE}})
	require.NoError(t, err)
	start := make(chan struct{})
	var jobs sync.WaitGroup
	var ids []int32
	for _, summary := range []string{"first", "second"} {
		a, err := svc.CreateAttachment(ctx, &apipb.CreateAttachmentRequest{Attachment: &apipb.Attachment{
			Filename: "voice.wav", Type: "audio/wav", Content: []byte("RIFF"), Memo: &memo.Name,
		}})
		require.NoError(t, err)
		uid, err := ExtractAttachmentUIDFromName(a.Name)
		require.NoError(t, err)
		row, err := svc.Store.GetAttachment(ctx, &store.FindAttachment{UID: &uid})
		require.NoError(t, err)
		ids = append(ids, row.ID)
		require.NoError(t, svc.Store.UpdateAttachment(ctx, &store.UpdateAttachment{ID: row.ID, Payload: &storepb.AttachmentPayload{
			Transcription: &storepb.AttachmentTranscription{Status: storepb.AttachmentTranscriptionStatus_PENDING},
		}}))
		jobs.Go(func() {
			<-start
			if err := svc.finishTranscription(ctx, row.ID, &storepb.AttachmentTranscription{
				Status: storepb.AttachmentTranscriptionStatus_COMPLETED, Text: "original", Summary: summary,
			}); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	jobs.Wait()
	saved, err := svc.GetMemo(ctx, &apipb.GetMemoRequest{Name: memo.Name})
	require.NoError(t, err)
	applied := 0
	for _, id := range ids {
		a, err := svc.Store.GetAttachment(ctx, &store.FindAttachment{ID: &id})
		require.NoError(t, err)
		tr := a.Payload.Transcription
		require.Equal(t, storepb.AttachmentTranscriptionStatus_COMPLETED, tr.Status)
		if tr.SummaryAppliedMemoId != 0 {
			require.Equal(t, "#tag\n\n"+tr.Summary, saved.Content)
			applied++
		}
	}
	require.Equal(t, 1, applied)
}
