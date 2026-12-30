import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import copy from "copy-to-clipboard";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import AudioAttachmentItem from "@/components/MemoMetadata/Attachment/AudioAttachmentItem";
import { memoKeys } from "@/hooks/useMemoQueries";
import i18n from "@/i18n";
import { toast } from "@/lib/toast";
import { AttachmentSchema, AttachmentTranscription_Status as Status } from "@/types/proto/api/attachment_service_pb";
import { MemoSchema } from "@/types/proto/api/memo_service_pb";

const api = vi.hoisted(() => ({ transcribeAttachment: vi.fn(), getAttachment: vi.fn(), getMemo: vi.fn(), updateMemo: vi.fn() }));
vi.mock("@/connect", () => ({ attachmentServiceClient: api, memoServiceClient: api, userServiceClient: {} }));
vi.mock("copy-to-clipboard", () => ({ default: vi.fn(() => true) }));
vi.mock("@/lib/toast", () => ({ toast: { add: vi.fn() }, showErrorToast: vi.fn() }));

beforeAll(() => i18n.changeLanguage("en"));

const recording = (status?: Status, text = "", error = "", summary = "", provider = "") =>
  create(AttachmentSchema, {
    name: "attachments/voice",
    filename: "voice.wav",
    type: "audio/wav",
    size: 10n,
    transcription: status === undefined ? undefined : { status, text, error, summary, provider },
  });

const card = (attachment = recording(), content = "original", manage = true) => {
  const client = new QueryClient();
  const memo = create(MemoSchema, { name: "memos/note", content, attachments: [attachment] });
  const view = (audio: typeof attachment) => (
    <QueryClientProvider client={client}>
      <AudioAttachmentItem attachment={audio} sourceUrl="/voice.wav" memo={memo} canManageMemo={manage} canTranscribe />
    </QueryClientProvider>
  );
  const { container, rerender } = render(view(attachment));
  return { client, memo, audio: container.querySelector("audio")!, refresh: (next: typeof attachment) => rerender(view(next)) };
};

const button = (name: string) => screen.getByRole("button", { name });
afterEach(() => {
  vi.useRealTimers();
  vi.clearAllMocks();
});

describe("inline audio transcription", () => {
  it("appends the selected summary or transcript and keeps the source collapsed initially", async () => {
    await i18n.changeLanguage("zh-Hans");
    try {
      const { memo, refresh } = card(recording(Status.COMPLETED, "逐字稿", "", "会议总结", "getnote"));
      expect(screen.queryByText("Get笔记")).toBeNull();
      expect(screen.queryByText("插入总结")).toBeNull();
      fireEvent.click(button("展开"));
      expect(screen.getByText("Get笔记")).toBeInTheDocument();
      expect(screen.getByText("逐字稿")).toBeInTheDocument();
      expect(screen.queryByText("插入正文")).toBeNull();
      let content = "最新正文";
      for (const [label, value] of [
        ["插入总结", "会议总结"],
        ["插入原文", "逐字稿"],
      ]) {
        api.getMemo.mockResolvedValueOnce(create(MemoSchema, { ...memo, content }));
        content += "\n\n" + value;
        api.updateMemo.mockResolvedValueOnce(create(MemoSchema, { ...memo, content }));
        fireEvent.click(button(label));
        await waitFor(() => expect(button(label)).toBeEnabled());
        expect(api.updateMemo.mock.lastCall?.[0].memo.content).toBe(content);
      }
      refresh(recording(Status.COMPLETED, "逐字稿", "", "  ", "paraformer-v2"));
      expect(screen.getByText("Paraformer")).toBeInTheDocument();
      expect(screen.queryByText("插入总结")).toBeNull();
      expect(screen.queryByText("插入原文")).toBeNull();
      expect(button("插入正文")).toBeInTheDocument();
    } finally {
      await act(() => i18n.changeLanguage("en"));
    }
  });

  it("hides both insert actions while pending and displays an unknown provider verbatim", () => {
    const { refresh } = card(recording(Status.PENDING, "words", "", "prior summary", "custom-asr"));
    fireEvent.click(button("Transcribing…"));
    expect(screen.queryByText("Insert summary")).toBeNull();
    expect(screen.queryByText("Insert transcript")).toBeNull();
    refresh(recording(Status.COMPLETED, "words", "", "summary", "custom-asr"));
    expect(screen.getByText("custom-asr")).toBeInTheDocument();
    expect(button("Insert summary")).toBeInTheDocument();
    expect(button("Insert transcript")).toBeInTheDocument();
  });

  it("starts collapsed, seeks, cycles playback speeds and copies or downloads without modifying the memo", async () => {
    const { audio } = card(recording(Status.COMPLETED, "spoken words"));
    expect(button("Expand")).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByText("spoken words")).toBeNull();
    Object.defineProperty(audio, "duration", { value: 13 });
    fireEvent.durationChange(audio);
    expect(screen.getByText("00:13")).toBeInTheDocument();
    fireEvent.play(audio);
    fireEvent.change(screen.getByRole("slider"), { target: { value: "5" } });
    expect(audio.currentTime).toBe(5);
    expect(screen.getByText("00:05 / 00:13")).toBeInTheDocument();
    fireEvent.click(button("Expand"));
    expect(screen.getByText("spoken words")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Download" })).toHaveAttribute("download", "voice.wav");
    for (const rate of [1.25, 1.5, 2, 0.75, 1]) {
      fireEvent.click(button(`Playback speed ${audio.playbackRate}x`));
      expect(audio.playbackRate).toBe(rate);
    }
    fireEvent.click(button("Copy"));
    await waitFor(() => expect(toast.add).toHaveBeenCalledWith({ type: "success", title: "Copied" }));
    expect(copy).toHaveBeenCalledWith("spoken words");
    fireEvent.click(button("Collapse"));
    expect(audio).toBeInTheDocument();
    expect(screen.queryByText("spoken words")).toBeNull();
    expect(api.updateMemo).not.toHaveBeenCalled();
  });

  it.each([
    ["original  \n", "original\n\nspoken"],
    [" \n ", "spoken"],
  ])("only appends to content on an explicit insert into %j", async (content, expected) => {
    const { memo } = card(recording(Status.COMPLETED, "spoken"), "stale feed text");
    api.getMemo.mockResolvedValueOnce(create(MemoSchema, { ...memo, content }));
    const update = Promise.withResolvers<typeof memo>();
    api.updateMemo.mockReturnValueOnce(update.promise);
    fireEvent.click(button("Expand"));
    expect(api.updateMemo).not.toHaveBeenCalled();
    fireEvent.click(button("Insert into memo"));
    await waitFor(() => expect(button("Insert into memo")).toBeDisabled());
    fireEvent.click(button("Insert into memo"));
    await waitFor(() => expect(api.updateMemo).toHaveBeenCalledTimes(1));
    expect(api.updateMemo.mock.calls[0][0]).toMatchObject({
      memo: { name: memo.name, content: expected },
      updateMask: { paths: ["content"] },
    });
    update.resolve(create(MemoSchema, { ...memo, content: expected }));
    await waitFor(() => expect(toast.add).toHaveBeenCalledWith({ type: "success", title: "Inserted into memo" }));
  });

  it("starts the RPC from a collapsed card and polls until completed", async () => {
    vi.useFakeTimers();
    api.transcribeAttachment.mockResolvedValueOnce(recording(Status.PENDING));
    api.getAttachment.mockResolvedValueOnce(recording(Status.COMPLETED, "new transcript"));
    const { client } = card();
    const invalidate = vi.spyOn(client, "invalidateQueries");
    await act(async () => {
      fireEvent.click(button("Transcribe"));
    });
    expect(api.transcribeAttachment).toHaveBeenCalledWith({ name: "attachments/voice" });
    expect(screen.getByText("Transcribing audio…")).toBeInTheDocument();
    expect(button("Transcribe")).toBeDisabled();
    await act(() => vi.advanceTimersByTimeAsync(2999));
    expect(api.getAttachment).not.toHaveBeenCalled();
    await act(() => vi.advanceTimersByTimeAsync(1));
    expect(screen.getByText("new transcript")).toBeInTheDocument();
    expect(invalidate).toHaveBeenCalledWith({ queryKey: memoKeys.all });
    await act(() => vi.advanceTimersByTimeAsync(6000));
    expect(api.getAttachment).toHaveBeenCalledTimes(1);
    expect(api.updateMemo).not.toHaveBeenCalled();
    api.transcribeAttachment.mockResolvedValueOnce(recording(Status.PENDING));
    await act(async () => {
      fireEvent.click(button("Re-transcribe"));
    });
    expect(api.transcribeAttachment).toHaveBeenCalledTimes(2);
  });

  it("stops polling on an SSE refresh, retains prior text after failure and allows retry", async () => {
    vi.useFakeTimers();
    const { refresh } = card(recording(Status.PENDING));
    expect(button("Transcribing…")).toHaveAttribute("aria-expanded", "false");
    refresh(recording(Status.FAILED, "prior text", "provider unavailable"));
    await act(() => vi.advanceTimersByTimeAsync(6000));
    expect(api.getAttachment).not.toHaveBeenCalled();
    fireEvent.click(button("Failed"));
    expect(screen.getByText("prior text")).toBeInTheDocument();
    expect(screen.getByText(/provider unavailable/)).toBeInTheDocument();
    expect(button("Insert into memo")).toBeInTheDocument();
    expect(button("Copy")).toBeInTheDocument();
    api.transcribeAttachment.mockResolvedValueOnce(recording(Status.PENDING));
    await act(async () => {
      fireEvent.click(button("Retry"));
    });
    expect(api.transcribeAttachment).toHaveBeenCalledTimes(1);
  });

  it("serializes concurrent inserts from two audio cards on the same memo", async () => {
    const client = new QueryClient();
    const firstAudio = create(AttachmentSchema, {
      name: "attachments/voice-1",
      filename: "first.wav",
      type: "audio/wav",
      size: 10n,
      transcription: { status: Status.COMPLETED, text: "first clip", error: "" },
    });
    const secondAudio = create(AttachmentSchema, {
      name: "attachments/voice-2",
      filename: "second.wav",
      type: "audio/wav",
      size: 10n,
      transcription: { status: Status.COMPLETED, text: "second clip", error: "" },
    });
    const memo = create(MemoSchema, { name: "memos/shared-note", content: "base", attachments: [firstAudio, secondAudio] });
    let serverContent = "base";
    const firstUpdate = Promise.withResolvers<typeof memo>();
    api.getMemo.mockImplementation(async () => create(MemoSchema, { ...memo, content: serverContent }));
    api.updateMemo
      .mockImplementationOnce((req: { memo: { content: string } }) => {
        serverContent = req.memo.content;
        return firstUpdate.promise;
      })
      .mockImplementationOnce(async (req: { memo: { content: string } }) => {
        serverContent = req.memo.content;
        return create(MemoSchema, { ...memo, content: serverContent });
      });

    render(
      <QueryClientProvider client={client}>
        <AudioAttachmentItem attachment={firstAudio} sourceUrl="/1.wav" memo={memo} canManageMemo canTranscribe />
        <AudioAttachmentItem attachment={secondAudio} sourceUrl="/2.wav" memo={memo} canManageMemo canTranscribe />
      </QueryClientProvider>,
    );

    const expandButtons = screen.getAllByRole("button", { name: "Expand" });
    fireEvent.click(expandButtons[0]);
    fireEvent.click(expandButtons[1]);
    const insertButtons = screen.getAllByRole("button", { name: "Insert into memo" });
    fireEvent.click(insertButtons[0]);
    fireEvent.click(insertButtons[1]);

    await waitFor(() => expect(api.updateMemo).toHaveBeenCalledTimes(1));
    expect(api.updateMemo.mock.calls[0][0].memo.content).toBe("base\n\nfirst clip");
    firstUpdate.resolve(create(MemoSchema, { ...memo, content: "base\n\nfirst clip" }));

    await waitFor(() => expect(api.updateMemo).toHaveBeenCalledTimes(2));
    expect(api.updateMemo.mock.calls[1][0].memo.content).toBe("base\n\nfirst clip\n\nsecond clip");
  });

  it("recovers the insert queue cleanly after a failed insert so a subsequent insert succeeds", async () => {
    const client = new QueryClient();
    const firstAudio = create(AttachmentSchema, {
      name: "attachments/voice-fail",
      filename: "fail.wav",
      type: "audio/wav",
      size: 10n,
      transcription: { status: Status.COMPLETED, text: "first clip", error: "" },
    });
    const secondAudio = create(AttachmentSchema, {
      name: "attachments/voice-ok",
      filename: "ok.wav",
      type: "audio/wav",
      size: 10n,
      transcription: { status: Status.COMPLETED, text: "second clip", error: "" },
    });
    const memo = create(MemoSchema, { name: "memos/recover-note", content: "base", attachments: [firstAudio, secondAudio] });
    api.getMemo.mockResolvedValue(memo);
    api.updateMemo
      .mockRejectedValueOnce(new Error("network down"))
      .mockResolvedValueOnce(create(MemoSchema, { ...memo, content: "base\n\nsecond clip" }));

    render(
      <QueryClientProvider client={client}>
        <AudioAttachmentItem attachment={firstAudio} sourceUrl="/fail.wav" memo={memo} canManageMemo canTranscribe />
        <AudioAttachmentItem attachment={secondAudio} sourceUrl="/ok.wav" memo={memo} canManageMemo canTranscribe />
      </QueryClientProvider>,
    );

    const expandButtons = screen.getAllByRole("button", { name: "Expand" });
    fireEvent.click(expandButtons[0]);
    fireEvent.click(expandButtons[1]);
    const insertButtons = screen.getAllByRole("button", { name: "Insert into memo" });
    fireEvent.click(insertButtons[0]);
    fireEvent.click(insertButtons[1]);

    await waitFor(() => expect(api.updateMemo).toHaveBeenCalledTimes(2));
    expect(api.updateMemo.mock.calls[1][0].memo.content).toBe("base\n\nsecond clip");
  });

  it("caps polling after two minutes even when the server stays pending", async () => {
    vi.useFakeTimers();
    api.getAttachment.mockResolvedValue(recording(Status.PENDING));
    card(recording(Status.PENDING));
    await act(() => vi.advanceTimersByTimeAsync(180_000));
    expect(api.getAttachment).toHaveBeenCalledTimes(40);
  });

  it("hides mutations for readers and offers no text actions for silent audio", () => {
    const { refresh } = card(recording(Status.COMPLETED, "words", "", "summary", "getnote"), "", false);
    fireEvent.click(button("Expand"));
    expect(button("Copy")).toBeInTheDocument();
    expect(screen.queryByText("Re-transcribe")).toBeNull();
    expect(screen.queryByText("Insert into memo")).toBeNull();
    expect(screen.queryByText("Insert summary")).toBeNull();
    expect(screen.queryByText("Insert transcript")).toBeNull();
    refresh(recording(Status.COMPLETED, "  "));
    expect(screen.getByText("No speech detected")).toBeInTheDocument();
    expect(screen.queryByText("Copy")).toBeNull();
  });

  it.each([{ externalLink: "https://example.org/a.wav" }, { size: 26n * 1024n * 1024n }, { type: "audio/unsupported" }])(
    "keeps ineligible audio downloadable without recognition",
    (fields) => {
      card(create(AttachmentSchema, { ...recording(), ...fields }));
      fireEvent.click(button("Expand"));
      expect(screen.getByText(/voice.wav/)).toBeInTheDocument();
      expect(screen.getByText("Download")).toBeInTheDocument();
      expect(screen.queryByText("Transcribe")).toBeNull();
    },
  );
});
