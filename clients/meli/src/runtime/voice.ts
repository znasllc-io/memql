import { problem, type MeliMessage } from "../problems";
import { useCallback, useEffect, useRef, useState } from "react";
import {
  openMicrophone,
  type MicCapture,
} from "@znasllc-io/memql-sdk-core/transport";
import { pushToTalk } from "@znasllc-io/memql-sdk-core/voice";
import type { MeliClient } from "./client";
export function useVoice(client: MeliClient, send: (s: string) => void) {
  const [phase, setPhase] = useState<
      "idle" | "starting" | "listening" | "transcribing"
    >("idle"),
    [partial, setPartial] = useState(""),
    [error, report] = useState<MeliMessage>("");
  const notify = useRef(send);
  notify.current = send;
  const active = useRef<{
    c: AbortController;
    mic?: MicCapture;
    finish: boolean;
  } | null>(null);
  useEffect(
    () => () => {
      const s = active.current;
      active.current = null;
      s?.c.abort();
      void s?.mic?.stop();
    },
    [client],
  );
  const toggle = useCallback(async () => {
    const current = active.current;
    if (current) {
      current.finish = true;
      if (current.mic) {
        setPhase("transcribing");
        await current.mic.stop();
      }
      return;
    }
    const s: { c: AbortController; mic?: MicCapture; finish: boolean } = {
      c: new AbortController(),
      finish: false,
    };
    active.current = s;
    setPhase("starting");
    setPartial("");
    report("");
    try {
      s.mic = await openMicrophone();
      if (s.c.signal.aborted) return;
      setPhase(s.finish ? "transcribing" : "listening");
      const response = pushToTalk(client.connection.dispatcher, s.mic.audio, {
        audio: { encoding: "pcm16", sampleRate: s.mic.sampleRate, channels: 1 },
        signal: s.c.signal,
        onPartial: (p) => {
          if (!s.c.signal.aborted) setPartial(p.text);
        },
      });
      if (s.finish) await s.mic.stop();
      const final = await response;
      if (!s.c.signal.aborted && final.text.trim())
        notify.current(final.text.trim());
    } catch (e) {
      if (!s.c.signal.aborted)
        report(
          problem(
            e,
            "Meli couldn’t hear your message. Check your microphone and try again.",
          ),
        );
    } finally {
      await s.mic?.stop();
      if (active.current === s) {
        active.current = null;
        setPhase("idle");
        setPartial("");
      }
    }
  }, [client]);
  return {
    state: { phase, problem: error ? { message: error } : undefined },
    partial,
    toggle,
  };
}
