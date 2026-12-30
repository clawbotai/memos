import { ConnectError } from "@connectrpc/connect";
import { useCallback, useEffect, useRef, useState } from "react";
import { showErrorToast, toast } from "@/lib/toast";
import type { Attachment } from "@/types/proto/api/attachment_service_pb";
import { useTranslate } from "@/utils/i18n";
import { transcriptionService } from "../services";
import type { LocalFile } from "../types/attachment";

/** Transcribes a saved attachment or local file into the draft without changing the original audio. */
export const useAttachmentTranscription = (onText: (text: string) => void) => {
  const t = useTranslate();
  const [transcribingAttachment, setTranscribingAttachment] = useState<string>();
  const request = useRef<AbortController | undefined>(undefined);

  useEffect(() => () => request.current?.abort(), []);

  const transcribeAttachment = useCallback(
    async (attachment: Attachment | LocalFile) => {
      if (request.current) return;
      const controller = new AbortController();
      request.current = controller;
      const local = "file" in attachment;
      setTranscribingAttachment(local ? attachment.previewUrl : attachment.name);
      try {
        const text = (
          await (local
            ? transcriptionService.transcribeFile(attachment.file, controller.signal)
            : transcriptionService.transcribeAttachment(attachment, controller.signal))
        ).trim();
        if (controller.signal.aborted) return;
        if (!text) {
          showErrorToast(t("editor.audio-recorder.transcribe-empty"));
          return;
        }
        onText(text);
        toast.add({ title: t("editor.audio-recorder.transcribe-success"), type: "success" });
      } catch (error) {
        if (!controller.signal.aborted) {
          // Server errors explain themselves; download and network failures get the translated fallback.
          showErrorToast((error instanceof ConnectError && error.rawMessage) || t("editor.audio-recorder.transcribe-error"));
        }
      } finally {
        request.current = undefined;
        if (!controller.signal.aborted) setTranscribingAttachment(undefined);
      }
    },
    [onText, t],
  );

  return { transcribeAttachment, transcribingAttachment };
};
