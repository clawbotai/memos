import { useQueryClient } from "@tanstack/react-query";
import { Badge, Button, buttonClasses, Spinner } from "@usememos/ui";
import copy from "copy-to-clipboard";
import { ChevronDownIcon, ChevronUpIcon, PauseIcon, PlayIcon } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useAudioTranscription } from "@/hooks/useAudioTranscription";
import { memoDetailQueryOptions, useUpdateMemo } from "@/hooks/useMemoQueries";
import { useNearViewport } from "@/hooks/useNearViewport";
import { handleError } from "@/lib/error";
import { showErrorToast, toast } from "@/lib/toast";
import { type Attachment, AttachmentTranscription_Status as Status } from "@/types/proto/api/attachment_service_pb";
import type { Memo } from "@/types/proto/api/memo_service_pb";
import { useTranslate } from "@/utils/i18n";
import { formatAudioTime, toggleAudioPlayback } from "./attachmentHelpers";

const AUDIO_PLAYBACK_RATES = [1, 1.25, 1.5, 2, 0.75];
const SUPPORTED_AUDIO_TYPES = new Set([
  "audio/aac",
  "audio/aiff",
  "audio/flac",
  "audio/mpeg",
  "audio/mp3",
  "audio/mp4",
  "audio/mpga",
  "audio/ogg",
  "audio/wav",
  "audio/x-wav",
  "audio/x-flac",
  "audio/x-m4a",
  "audio/webm",
]);
const clock = (seconds: number) => formatAudioTime(seconds).padStart(5, "0");

// Serialize "insert into memo" updates per memo so clicking insert on two audio cards
// in the same memo appends sequentially without clobbering each other's text.
const memoInsertQueues = new Map<string, Promise<void>>();
const enqueueMemoInsert = (memoName: string, task: () => Promise<void>): Promise<void> => {
  const prev = memoInsertQueues.get(memoName) ?? Promise.resolve();
  const next = prev.then(task);
  const settled = next
    .catch(() => undefined)
    .finally(() => {
      if (memoInsertQueues.get(memoName) === settled) {
        memoInsertQueues.delete(memoName);
      }
    });
  memoInsertQueues.set(memoName, settled);
  return next;
};

interface AudioProgressBarProps {
  filename: string;
  currentTime: number;
  duration: number;
  onSeek: (value: number) => void;
}

const AudioProgressBar = ({ filename, currentTime, duration, onSeek }: AudioProgressBarProps) => {
  const t = useTranslate();
  const progressPercent = duration > 0 ? (currentTime / duration) * 100 : 0;
  return (
    <div className="relative flex h-4 min-w-6 flex-1 items-center">
      <div className="absolute inset-x-0 h-1 rounded-full bg-mu-line" />
      <div className="absolute start-0 h-1 rounded-full bg-mu-primary/60" style={{ width: `${Math.min(progressPercent, 100)}%` }} />
      <input
        type="range"
        min={0}
        max={duration || 1}
        step={0.1}
        value={Math.min(currentTime, duration || 0)}
        onChange={(e) => onSeek(Number(e.target.value))}
        aria-label={t("audio-player.seek", { name: filename })}
        className="relative z-10 h-4 w-full min-w-0 cursor-pointer appearance-none border border-transparent bg-transparent mu-focus disabled:cursor-default
          [&::-webkit-slider-runnable-track]:h-1 [&::-webkit-slider-runnable-track]:rounded-full
          [&::-webkit-slider-runnable-track]:bg-transparent
          [&::-webkit-slider-thumb]:mt-[-4px] [&::-webkit-slider-thumb]:size-3 [&::-webkit-slider-thumb]:appearance-none
          [&::-webkit-slider-thumb]:rounded-full [&::-webkit-slider-thumb]:border [&::-webkit-slider-thumb]:border-mu-line
          [&::-webkit-slider-thumb]:bg-mu-canvas
          [&::-moz-range-track]:h-1 [&::-moz-range-track]:rounded-full [&::-moz-range-track]:bg-transparent
          [&::-moz-range-thumb]:size-3 [&::-moz-range-thumb]:rounded-full [&::-moz-range-thumb]:border
          [&::-moz-range-thumb]:border-mu-line [&::-moz-range-thumb]:bg-mu-canvas"
        disabled={duration === 0}
      />
    </div>
  );
};

interface AudioAttachmentItemProps {
  attachment: Attachment;
  sourceUrl: string;
  memo?: Memo;
  canManageMemo?: boolean;
  canManageAttachment?: boolean;
  canTranscribe?: boolean;
}

const AudioAttachmentItem = ({
  attachment,
  sourceUrl,
  memo,
  canManageMemo,
  canManageAttachment,
  canTranscribe,
}: AudioAttachmentItemProps) => {
  const t = useTranslate();
  const { filename, size, type, externalLink } = attachment;
  const { transcription, pending: recognizing, transcribe } = useAudioTranscription(attachment);
  const pending = recognizing || transcribe.isPending;
  const [isInserting, setIsInserting] = useState(false);
  const queryClient = useQueryClient();
  const updateMemo = useUpdateMemo(memo?.name);
  const { ref: cardRef, isNearViewport } = useNearViewport<HTMLDivElement>();
  const audioRef = useRef<HTMLAudioElement>(null);
  const [expanded, setExpanded] = useState(false);
  const [hasInteracted, setHasInteracted] = useState(false);
  const [isPlaying, setIsPlaying] = useState(false);
  const [currentTime, setCurrentTime] = useState(0);
  const [duration, setDuration] = useState(0);
  const [playbackRate, setPlaybackRate] = useState(1);
  const status = transcription?.status ?? Status.STATUS_UNSPECIFIED;
  const text = transcription?.text.trim() ?? "";
  const summary = transcription?.summary.trim() ?? "";
  const provider = transcription?.provider.trim();
  const providerLabel = provider === "getnote" ? "Get笔记" : provider === "paraformer-v2" ? "Paraformer" : provider;
  const canInsert = memo && canManageMemo && !pending;
  const completed = status === Status.COMPLETED;
  const failed = status === Status.FAILED;
  const eligible =
    canTranscribe &&
    (canManageAttachment || canManageMemo) &&
    !externalLink &&
    size > 0n &&
    size <= 25n * 1024n * 1024n &&
    SUPPORTED_AUDIO_TYPES.has(type.split(";")[0].trim().toLowerCase());
  const startOnExpand = !expanded && !pending && status === Status.STATUS_UNSPECIFIED && eligible;

  useEffect(() => {
    if (audioRef.current) audioRef.current.playbackRate = playbackRate;
  }, [playbackRate]);

  const togglePlayback = () => {
    setHasInteracted(true);
    if (audioRef.current) {
      void toggleAudioPlayback(audioRef.current, sourceUrl, () => {
        setIsPlaying(false);
        showErrorToast(t("audio-player.play-error"));
      });
    }
  };

  const insert = async (content: string) => {
    if (!memo || isInserting) return;
    setIsInserting(true);
    try {
      await enqueueMemoInsert(memo.name, async () => {
        // A long-running transcription or sibling audio card may outlive the memo version in the feed.
        const latest = await queryClient.fetchQuery({ ...memoDetailQueryOptions(memo.name), staleTime: 0 });
        if (!latest) {
          showErrorToast(t("memo.parent-unavailable"));
          return;
        }
        const original = latest.content.trimEnd();
        await updateMemo.mutateAsync({
          update: { name: memo.name, content: original ? `${original}\n\n${content}` : content },
          updateMask: ["content"],
        });
        toast.add({ type: "success", title: t("audio-transcription.inserted-to-memo") });
      });
    } catch (error) {
      handleError(error, showErrorToast);
    } finally {
      setIsInserting(false);
    }
  };

  const copyText = async () => {
    if (await copy(text)) toast.add({ type: "success", title: t("message.copied") });
    else showErrorToast(t("common.error-occurred"));
  };

  const Chevron = expanded ? ChevronUpIcon : ChevronDownIcon;
  const action = failed ? t("common.retry") : completed ? t("audio-transcription.retranscribe") : t("audio-transcription.transcribe");

  const shouldPreloadMetadata = !externalLink && (isNearViewport || hasInteracted || expanded);

  return (
    <div ref={cardRef} className="w-full min-w-0 rounded-xl border border-mu-line/60 bg-mu-well/50 px-3 py-2.5 text-mu-text-secondary">
      <audio
        ref={audioRef}
        src={shouldPreloadMetadata ? sourceUrl : undefined}
        preload={shouldPreloadMetadata ? "metadata" : "none"}
        className="hidden"
        onDurationChange={({ currentTarget }) => setDuration(Number.isFinite(currentTarget.duration) ? currentTarget.duration : 0)}
        onTimeUpdate={({ currentTarget }) => setCurrentTime(currentTarget.currentTime)}
        onPlay={() => setIsPlaying(true)}
        onPause={() => setIsPlaying(false)}
        onEnded={() => {
          setIsPlaying(false);
          setCurrentTime(0);
        }}
      />
      <div className="flex min-w-0 items-center gap-2">
        <Button
          variant="ghost"
          size="sm"
          icon={isPlaying ? <PauseIcon /> : <PlayIcon />}
          aria-label={t(isPlaying ? "audio-player.pause" : "audio-player.play", { name: filename })}
          onClick={togglePlayback}
        />
        <AudioProgressBar
          filename={filename}
          currentTime={currentTime}
          duration={duration}
          onSeek={(value) => {
            if (audioRef.current) audioRef.current.currentTime = value;
            setCurrentTime(value);
          }}
        />
        <span className="mu-caption shrink-0 whitespace-nowrap tabular-nums" dir="ltr">
          {isPlaying && `${clock(currentTime)} / `}
          {duration > 0 ? clock(duration) : "--:--"}
        </span>
        <Button
          variant="ghost"
          size="xs"
          className={failed ? "max-w-[40%] text-mu-warning" : "max-w-[40%]"}
          icon={pending ? <Spinner size="xs" aria-hidden /> : undefined}
          iconEnd={!pending && !startOnExpand ? <Chevron /> : undefined}
          aria-expanded={expanded}
          onClick={() => {
            setExpanded(!expanded);
            if (startOnExpand) transcribe.mutate();
          }}
        >
          <span className="truncate">
            {pending
              ? t("audio-transcription.transcribing")
              : startOnExpand
                ? action
                : expanded
                  ? t("common.collapse")
                  : failed
                    ? t("audio-transcription.transcribe-failed")
                    : t("common.expand")}
          </span>
        </Button>
      </div>
      {expanded && (
        <div className="mt-2 flex flex-col gap-2 mu-body">
          {pending ? (
            <div className="flex items-center gap-1" role="status">
              <Spinner size="xs" aria-hidden />
              {t("audio-transcription.transcribing-detail")}
            </div>
          ) : (
            <>
              {failed && (
                <p className="wrap-anywhere text-mu-warning">
                  {t("audio-transcription.transcribe-failed")} {transcription?.error}
                </p>
              )}
              {text && <p className="select-text whitespace-pre-wrap wrap-anywhere">{text}</p>}
              {completed && !text && <p>{t("audio-transcription.empty-transcript")}</p>}
              {status === Status.STATUS_UNSPECIFIED && (
                <p className="truncate">
                  {filename} · {t("audio-transcription.not-transcribed")}
                </p>
              )}
            </>
          )}
          <div className="flex flex-wrap items-center gap-1">
            {providerLabel && (
              <Badge size="xs" tone="outline" className="max-w-full text-mu-text-secondary">
                <span className="truncate">{providerLabel}</span>
              </Badge>
            )}
            {eligible && (
              <Button variant="ghost" size="xs" disabled={pending} onClick={() => transcribe.mutate()}>
                {action}
              </Button>
            )}
            {canInsert && summary && summary !== text && (
              <Button variant="ghost" size="xs" disabled={isInserting} onClick={() => insert(summary)}>
                {t("audio-transcription.insert-summary")}
              </Button>
            )}
            {canInsert && (text || summary) && (
              <Button variant="ghost" size="xs" disabled={isInserting} onClick={() => insert(text || summary)}>
                {t(summary && summary !== text ? "audio-transcription.insert-transcript" : "audio-transcription.insert-to-memo")}
              </Button>
            )}
            <div className="flex flex-auto flex-wrap items-center gap-1">
              {!pending && text && (
                <Button variant="ghost" size="xs" onClick={copyText}>
                  {t("common.copy")}
                </Button>
              )}
              {sourceUrl && (
                <a href={sourceUrl} download={filename} title={filename} className={buttonClasses({ variant: "ghost", size: "xs" })}>
                  {t("common.download")}
                </a>
              )}
              <Button
                variant="ghost"
                size="xs"
                className="ms-auto"
                aria-label={t("audio-player.speed", { rate: playbackRate })}
                onClick={() =>
                  setPlaybackRate((rate) => AUDIO_PLAYBACK_RATES[(AUDIO_PLAYBACK_RATES.indexOf(rate) + 1) % AUDIO_PLAYBACK_RATES.length])
                }
              >
                {playbackRate}x
              </Button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
};

export default AudioAttachmentItem;
