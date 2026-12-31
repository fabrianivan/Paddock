// One line to tell alchemica what to do: "build WEB-12", "task api: add /health", "approve 3f2a".
import { CornerDownLeft, Sparkles } from "lucide-react";
import { useEffect, useRef, useState, type FormEvent } from "react";
import { useUpsertJob } from "@/data";
import { api } from "@/lib/api";
import type { Job } from "@/lib/types";
import { Kbd } from "@/components/ui";
import { useToast } from "@/components/toast";

export function CommandBar({ onJob }: { onJob: (job: Job) => void }) {
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  const input = useRef<HTMLInputElement>(null);
  const upsert = useUpsertJob();
  const toast = useToast();

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const el = document.activeElement as HTMLElement | null;
      if (e.key === "/" && !["INPUT", "TEXTAREA", "SELECT"].includes(el?.tagName || "") && !el?.isContentEditable) {
        e.preventDefault();
        input.current?.focus();
      }
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, []);

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const t = text.trim();
    if (!t) return;
    setBusy(true);
    try {
      const res = await api.post<{ message: string; job?: Job }>("/command", { text: t });
      setText("");
      if (res.job) {
        upsert(res.job);
        onJob(res.job);
      }
      toast(res.message, "ok");
    } catch (err) {
      toast((err as Error).message, "bad");
    } finally {
      setBusy(false);
    }
  };

  return (
    <form onSubmit={submit} className="relative" role="search" aria-label="Command">
      <Sparkles className="pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2 text-accent" aria-hidden />
      <input
        ref={input}
        value={text}
        onChange={(e) => setText(e.target.value)}
        disabled={busy}
        aria-label="Tell alchemica what to do"
        placeholder="Tell alchemica what to do: build WEB-12 · task api: add a /health endpoint · help"
        className="h-11 w-full rounded-xl border border-line bg-surface pr-16 pl-9 text-sm shadow-xs placeholder:text-muted/80 focus:border-accent focus:ring-2 focus:ring-accent/25 focus:outline-none"
      />
      <span className="pointer-events-none absolute top-1/2 right-3 flex -translate-y-1/2 items-center gap-1">
        {text ? (
          <Kbd>
            <CornerDownLeft className="inline size-3" aria-label="Enter" />
          </Kbd>
        ) : (
          <Kbd>/</Kbd>
        )}
      </span>
    </form>
  );
}
