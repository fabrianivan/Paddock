import { CircleCheck, CircleExclamationPoint, Info, X } from "lucide-react";
import { createContext, useCallback, useContext, useMemo, useState, type ReactNode } from "react";
import { cn } from "@/lib/format";

type ToastTone = "info" | "ok" | "bad";
interface Toast {
  id: number;
  text: string;
  tone: ToastTone;
}

const Ctx = createContext<(text: string, tone?: ToastTone) => void>(() => {});
let next = 1;

export function ToastProvider({ children }: { children: ReactNode }) {
  const [toasts, setToasts] = useState<Toast[]>([]);
  const dismiss = useCallback((id: number) => setToasts((t) => t.filter((x) => x.id !== id)), []);
  const show = useCallback(
    (text: string, tone: ToastTone = "info") => {
      const id = next++;
      setToasts((t) => [...t.slice(-3), { id, text, tone }]);
      window.setTimeout(() => dismiss(id), tone === "bad" ? 9000 : 4500);
    },
    [dismiss],
  );
  const value = useMemo(() => show, [show]);
  return (
    <Ctx.Provider value={value}>
      {children}
      <div aria-live="polite" className="pointer-events-none fixed inset-x-0 bottom-0 z-50 flex flex-col items-center gap-2 p-4 sm:items-end">
        {toasts.map((t) => {
          const Icon = t.tone === "bad" ? CircleExclamationPoint : t.tone === "ok" ? CircleCheck : Info;
          return (
            <div
              key={t.id}
              role={t.tone === "bad" ? "alert" : "status"}
              className={cn(
                "pointer-events-auto flex w-full max-w-sm items-start gap-2.5 rounded-xl border bg-surface px-3.5 py-3 text-sm shadow-lg",
                t.tone === "bad" ? "border-bad/30" : "border-line",
              )}
            >
              <Icon className={cn("mt-0.5 size-4 shrink-0", t.tone === "bad" ? "text-bad" : t.tone === "ok" ? "text-ok" : "text-info")} aria-hidden />
              <span className="min-w-0 flex-1 break-words">{t.text}</span>
              <button type="button" aria-label="Dismiss" className="-m-1 rounded p-1 text-muted hover:text-fg" onClick={() => dismiss(t.id)}>
                <X className="size-3.5" />
              </button>
            </div>
          );
        })}
      </div>
    </Ctx.Provider>
  );
}

export const useToast = () => useContext(Ctx);
