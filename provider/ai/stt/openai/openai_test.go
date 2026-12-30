package openai_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/usememos/memos/provider/ai"
	"github.com/usememos/memos/provider/ai/stt"
	sttopenai "github.com/usememos/memos/provider/ai/stt/openai"
)

func TestTranscribe(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/audio/transcriptions", r.URL.Path)
		require.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
		require.NoError(t, r.ParseMultipartForm(10<<20))
		require.Equal(t, "gpt-4o-transcribe", r.FormValue("model"))
		require.Equal(t, "json", r.FormValue("response_format"))
		require.Equal(t, "domain words", r.FormValue("prompt"))
		require.Equal(t, "en", r.FormValue("language"))
		require.NotContains(t, r.MultipartForm.Value, "languages[]")

		file, header, err := r.FormFile("file")
		require.NoError(t, err)
		defer file.Close()
		require.Equal(t, "voice.wav", header.Filename)
		require.Equal(t, "audio/wav", header.Header.Get("Content-Type"))

		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"text":     "hello world",
			"language": "en",
			"duration": 1.5,
		}))
	}))
	defer server.Close()

	transcriber, err := sttopenai.New(ai.ProviderConfig{
		Type:     ai.ProviderOpenAI,
		Endpoint: server.URL,
		APIKey:   "test-key",
	}, stt.ApplyOptions(nil))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	response, err := transcriber.Transcribe(ctx, stt.Request{
		Model:       "gpt-4o-transcribe",
		Filename:    "voice.wav",
		ContentType: "audio/wav",
		Audio:       strings.NewReader("RIFF"),
		Prompt:      "domain words",
		Language:    "en",
	})
	require.NoError(t, err)
	require.Equal(t, "hello world", response.Text)
	require.Empty(t, response.Summary)
	require.Empty(t, response.Provider)
	require.Equal(t, "en", response.Language)
}

func TestTranscribeBridgeMetadata(t *testing.T) {
	for _, tc := range []struct{ provider, summary string }{
		{"getnote", "总结\n\n- 决议"},
		{"paraformer-v2", ""},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(map[string]string{
					"text": "原文", "summary": tc.summary, "provider": tc.provider, "source_note_id": "123",
				}); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			client, err := sttopenai.New(ai.ProviderConfig{Endpoint: server.URL, APIKey: "test-key"}, stt.ApplyOptions(nil))
			require.NoError(t, err)
			res, err := client.Transcribe(t.Context(), stt.Request{Model: "whisper-1", Audio: strings.NewReader("RIFF")})
			require.NoError(t, err)
			require.Equal(t, "原文", res.Text)
			require.Equal(t, tc.summary, res.Summary)
			require.Equal(t, tc.provider, res.Provider)
		})
	}
}

func TestGPTTranscribe(t *testing.T) {
	for _, tc := range []struct {
		name         string
		hint         string
		detected     string
		wantLanguage string
	}{
		{"language hint", "fr", `[{"code":"fr"}]`, "fr"},
		{"auto detect", "", `[]`, ""},
		{"multilingual recording", "", `[{"code":"en"},{"code":"fr"}]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, r.ParseMultipartForm(10<<20))
				require.Equal(t, "gpt-transcribe", r.FormValue("model"))
				require.Equal(t, "Memos", r.FormValue("prompt"))
				require.NotContains(t, r.MultipartForm.Value, "language")
				if tc.hint == "" {
					require.NotContains(t, r.MultipartForm.Value, "languages[]")
				} else {
					require.Equal(t, []string{tc.hint}, r.MultipartForm.Value["languages[]"])
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"text":"Bonjour","languages":` + tc.detected + `}`))
			}))
			defer server.Close()
			transcriber, err := sttopenai.New(ai.ProviderConfig{Endpoint: server.URL, APIKey: "test-key"}, stt.ApplyOptions(nil))
			require.NoError(t, err)
			response, err := transcriber.Transcribe(t.Context(), stt.Request{
				Model:       "gpt-transcribe",
				Filename:    "voice.wav",
				ContentType: "audio/wav",
				Audio:       strings.NewReader("RIFF"),
				Prompt:      "Memos",
				Language:    tc.hint,
			})
			require.NoError(t, err)
			require.Equal(t, "Bonjour", response.Text)
			require.Equal(t, tc.wantLanguage, response.Language)
		})
	}
}
