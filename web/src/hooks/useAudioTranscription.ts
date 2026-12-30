import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { attachmentServiceClient } from "@/connect";
import { attachmentKeys } from "@/hooks/useAttachmentQueries";
import { memoKeys } from "@/hooks/useMemoQueries";
import { handleError } from "@/lib/error";
import { showErrorToast } from "@/lib/toast";
import { type Attachment, AttachmentTranscription_Status as Status } from "@/types/proto/api/attachment_service_pb";

export function useAudioTranscription({ name, transcription: saved }: Attachment) {
  const client = useQueryClient();
  const [transcription, setTranscription] = useState(saved);
  const pending = transcription?.status === Status.PENDING;
  const wasPending = useRef(pending);

  // A memo refresh (including SSE) supersedes the local RPC or polling result.
  useEffect(() => setTranscription(saved), [saved]);

  const transcribe = useMutation({
    mutationFn: () => attachmentServiceClient.transcribeAttachment({ name }),
    onSuccess: (result) => setTranscription(result.transcription),
    onError: (error) => handleError(error, showErrorToast),
  });

  useEffect(() => {
    if (wasPending.current && !pending) {
      void client.invalidateQueries({ queryKey: memoKeys.all });
      void client.invalidateQueries({ queryKey: attachmentKeys.lists() });
    }
    wasPending.current = pending;
    if (!pending) return;

    const controller = new AbortController();
    const { signal } = controller;
    const deadline = Date.now() + 120_000;
    let fetching = false;
    const timer = window.setInterval(async () => {
      if (Date.now() >= deadline) window.clearInterval(timer);
      if (fetching || Date.now() > deadline) return;
      fetching = true;
      try {
        const result = await attachmentServiceClient.getAttachment({ name }, { signal });
        if (!signal.aborted && result.transcription?.status !== Status.PENDING) setTranscription(result.transcription);
      } catch (error) {
        if (!signal.aborted) console.warn("Failed to refresh audio transcription", error);
      } finally {
        fetching = false;
      }
    }, 3000);
    return () => {
      window.clearInterval(timer);
      controller.abort();
    };
  }, [client, name, pending]);

  return { transcription, pending, transcribe };
}
