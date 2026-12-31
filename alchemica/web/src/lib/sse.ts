import { useEffect, useRef, useState } from "react";

export type StreamState = "connecting" | "open" | "retrying";

/**
 * Server-Sent Events from alchemica. `handlers` maps event names ("job", "event") to callbacks;
 * they may change between renders without reconnecting. The browser reconnects by itself and
 * sends Last-Event-ID, so nothing is missed after a hiccup.
 */
export function useEventStream(url: string | null, handlers: Record<string, (data: any) => void>): StreamState {
  const ref = useRef(handlers);
  ref.current = handlers;
  const [state, setState] = useState<StreamState>("connecting");
  const names = Object.keys(handlers).sort().join(",");

  useEffect(() => {
    if (!url) return;
    setState("connecting");
    const es = new EventSource(url, { withCredentials: true });
    es.onopen = () => setState("open");
    es.onerror = () => setState("retrying");
    const listeners = names.split(",").filter(Boolean).map((name) => {
      const fn = (m: MessageEvent) => {
        try {
          ref.current[name]?.(JSON.parse(m.data));
        } catch {
          /* a malformed message: skip it */
        }
      };
      es.addEventListener(name, fn);
      return [name, fn] as const;
    });
    return () => {
      listeners.forEach(([name, fn]) => es.removeEventListener(name, fn));
      es.close();
    };
  }, [url, names]);

  return state;
}
