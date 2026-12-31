// The app's building blocks. Styling lives here so pages stay about content.
import { LoaderCircle, X } from "lucide-react";
import {
  forwardRef,
  useEffect,
  useId,
  useRef,
  type ButtonHTMLAttributes,
  type HTMLAttributes,
  type InputHTMLAttributes,
  type ReactNode,
  type SelectHTMLAttributes,
  type TextareaHTMLAttributes,
} from "react";
import { cn, statusLabel } from "@/lib/format";

// ---- buttons -----------------------------------------------------------------------------------

type Variant = "primary" | "secondary" | "ghost" | "danger" | "danger-ghost";
type Size = "sm" | "md";

const VARIANTS: Record<Variant, string> = {
  primary: "bg-accent text-accent-fg shadow-sm hover:bg-accent/90 disabled:bg-accent/50",
  secondary: "border border-line bg-surface text-fg shadow-xs hover:bg-surface-2 disabled:text-muted",
  ghost: "text-fg hover:bg-surface-2 disabled:text-muted",
  danger: "bg-bad text-white shadow-sm hover:bg-bad/90 disabled:bg-bad/50",
  "danger-ghost": "text-bad hover:bg-bad-soft disabled:text-muted",
};
const SIZES: Record<Size, string> = { sm: "h-8 gap-1.5 px-2.5 text-[13px]", md: "h-9 gap-2 px-3.5 text-sm" };

export const buttonClass = (variant: Variant = "secondary", size: Size = "md", extra?: string) =>
  cn(
    "inline-flex shrink-0 select-none items-center justify-center rounded-lg font-medium whitespace-nowrap transition-colors",
    "disabled:cursor-not-allowed [&_svg]:size-4 [&_svg]:shrink-0",
    VARIANTS[variant],
    SIZES[size],
    extra,
  );

export interface ButtonProps extends ButtonHTMLAttributes<HTMLButtonElement> {
  variant?: Variant;
  size?: Size;
  busy?: boolean;
}

export const Button = forwardRef<HTMLButtonElement, ButtonProps>(function Button(
  { variant, size, busy, className, children, disabled, type = "button", ...rest },
  ref,
) {
  return (
    <button ref={ref} type={type} className={buttonClass(variant, size, className)} disabled={disabled || busy} aria-busy={busy || undefined} {...rest}>
      {busy && <LoaderCircle className="animate-spin" aria-hidden />}
      {children}
    </button>
  );
});

export function IconButton({ label, className, children, ...rest }: ButtonHTMLAttributes<HTMLButtonElement> & { label: string }) {
  return (
    <button
      type="button"
      aria-label={label}
      title={label}
      className={cn("inline-flex size-8 items-center justify-center rounded-lg text-muted hover:bg-surface-2 hover:text-fg [&_svg]:size-4", className)}
      {...rest}
    >
      {children}
    </button>
  );
}

// ---- surfaces ----------------------------------------------------------------------------------

export function Card({ className, ...rest }: HTMLAttributes<HTMLDivElement>) {
  return <div className={cn("rounded-xl border border-line bg-surface shadow-xs", className)} {...rest} />;
}

export function CardHeader({ title, description, actions, className, id }: { title: ReactNode; description?: ReactNode; actions?: ReactNode; className?: string; id?: string }) {
  return (
    <div className={cn("flex flex-wrap items-start justify-between gap-x-4 gap-y-2 px-5 pt-4 pb-3", className)}>
      <div className="min-w-0">
        <h2 id={id} className="text-[15px] font-semibold tracking-tight">{title}</h2>
        {description && <p className="mt-0.5 text-[13px] text-muted">{description}</p>}
      </div>
      {actions && <div className="flex flex-wrap items-center gap-2">{actions}</div>}
    </div>
  );
}

// ---- badges and status -------------------------------------------------------------------------

export type Tone = "neutral" | "accent" | "ok" | "warn" | "bad" | "info";
const TONES: Record<Tone, string> = {
  neutral: "bg-surface-2 text-muted ring-line",
  accent: "bg-accent-soft text-accent ring-accent/20",
  ok: "bg-ok-soft text-ok ring-ok/20",
  warn: "bg-warn-soft text-warn ring-warn/25",
  bad: "bg-bad-soft text-bad ring-bad/20",
  info: "bg-info-soft text-info ring-info/20",
};

export function Badge({ tone = "neutral", className, children, ...rest }: HTMLAttributes<HTMLSpanElement> & { tone?: Tone }) {
  return (
    <span className={cn("inline-flex h-5 items-center gap-1 rounded-md px-1.5 text-[11.5px] font-medium whitespace-nowrap ring-1 ring-inset [&_svg]:size-3", TONES[tone], className)} {...rest}>
      {children}
    </span>
  );
}

export const ACTIVE = new Set(["queued", "running", "publishing"]);
const STATUS_TONE: Record<string, Tone> = {
  queued: "neutral",
  running: "info",
  publishing: "info",
  awaiting_approval: "warn",
  done: "ok",
  failed: "bad",
  cancelled: "neutral",
};

export function StatusPill({ status, className }: { status: string; className?: string }) {
  const live = ACTIVE.has(status);
  return (
    <Badge tone={STATUS_TONE[status] || "neutral"} className={className}>
      {live && <span className="size-1.5 animate-pulse rounded-full bg-current" aria-hidden />}
      {status === "awaiting_approval" ? "needs approval" : statusLabel(status)}
    </Badge>
  );
}

export function Dot({ color, className }: { color: string; className?: string }) {
  // the color is the company's, set by an admin in config: applied through the CSSOM, never as markup
  return <span className={cn("inline-block size-2 shrink-0 rounded-full", className)} style={{ background: color }} aria-hidden />;
}

// ---- form controls -----------------------------------------------------------------------------

const field = "w-full rounded-lg border border-line-strong/70 bg-surface px-3 text-sm text-fg shadow-xs placeholder:text-muted/80 focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25 disabled:bg-surface-2 disabled:text-muted";

export const Input = forwardRef<HTMLInputElement, InputHTMLAttributes<HTMLInputElement>>(function Input({ className, ...rest }, ref) {
  return <input ref={ref} className={cn(field, "h-9", className)} {...rest} />;
});

export const Textarea = forwardRef<HTMLTextAreaElement, TextareaHTMLAttributes<HTMLTextAreaElement>>(function Textarea({ className, ...rest }, ref) {
  return <textarea ref={ref} className={cn(field, "min-h-20 py-2 leading-relaxed", className)} {...rest} />;
});

export function Select({ className, children, ...rest }: SelectHTMLAttributes<HTMLSelectElement>) {
  return (
    <select className={cn(field, "h-9 w-auto pr-8", className)} {...rest}>
      {children}
    </select>
  );
}

export function Field({ label, hint, children, htmlFor }: { label: ReactNode; hint?: ReactNode; children: ReactNode; htmlFor?: string }) {
  return (
    <div className="grid gap-1.5">
      <label htmlFor={htmlFor} className="text-[13px] font-medium">{label}</label>
      {children}
      {hint && <p className="text-xs text-muted">{hint}</p>}
    </div>
  );
}

/** An on/off switch: a real checkbox (keyboard, forms, screen readers), drawn as a switch. */
export function Switch({ checked, onChange, disabled, label, hint, id }: { checked: boolean; onChange: (on: boolean) => void; disabled?: boolean; label: ReactNode; hint?: ReactNode; id?: string }) {
  const auto = useId();
  const inputId = id || auto;
  return (
    <label htmlFor={inputId} className={cn("flex cursor-pointer items-center justify-between gap-4 py-3", disabled && "cursor-not-allowed opacity-60")}>
      <span className="min-w-0">
        <span className="block text-sm">{label}</span>
        {hint && <span className="mt-0.5 block text-[13px] text-muted">{hint}</span>}
      </span>
      <span className="relative inline-flex shrink-0">
        <input id={inputId} type="checkbox" role="switch" className="peer sr-only" checked={checked} disabled={disabled} onChange={(e) => onChange(e.target.checked)} />
        <span
          data-on={checked}
          className="switch-track h-6 w-10 rounded-full border border-line-strong bg-line-strong/70 transition-colors peer-checked:border-accent peer-checked:bg-accent peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-accent"
          aria-hidden
        />
        <span className="pointer-events-none absolute top-1 left-1 size-4 rounded-full bg-white shadow-sm ring-1 ring-black/10 transition-transform peer-checked:translate-x-4" aria-hidden />
      </span>
    </label>
  );
}

// ---- segmented control (tabs) ------------------------------------------------------------------

export interface Segment<T extends string> {
  value: T;
  label: ReactNode;
  count?: number | null;
  attention?: boolean;
  disabled?: boolean;
}

export function Segmented<T extends string>({ value, onChange, items, label, className, size = "md" }: { value: T; onChange: (v: T) => void; items: Segment<T>[]; label: string; className?: string; size?: Size }) {
  return (
    <div role="tablist" aria-label={label} className={cn("inline-flex max-w-full gap-0.5 overflow-x-auto rounded-lg bg-surface-2 p-0.5 scroll-thin", className)}>
      {items.map((it) => {
        const on = it.value === value;
        return (
          <button
            key={it.value}
            type="button"
            role="tab"
            aria-selected={on}
            disabled={it.disabled}
            onClick={() => onChange(it.value)}
            className={cn(
              "relative inline-flex shrink-0 items-center gap-1.5 rounded-md font-medium whitespace-nowrap transition-colors disabled:opacity-40",
              size === "sm" ? "h-7 px-2.5 text-[13px]" : "h-8 px-3 text-sm",
              on ? "bg-surface text-fg shadow-xs ring-1 ring-line" : "text-muted hover:text-fg",
            )}
          >
            {it.label}
            {it.count != null && it.count > 0 && (
              <span className={cn("rounded-full px-1.5 text-[11px] leading-4 font-semibold", it.attention ? "bg-warn text-white" : "bg-line text-muted")}>{it.count}</span>
            )}
          </button>
        );
      })}
    </div>
  );
}

// ---- feedback ----------------------------------------------------------------------------------

export function Spinner({ className }: { className?: string }) {
  return <LoaderCircle className={cn("size-4 animate-spin text-muted", className)} aria-hidden />;
}

export function Empty({ icon, title, children, className }: { icon?: ReactNode; title: ReactNode; children?: ReactNode; className?: string }) {
  return (
    <div className={cn("flex flex-col items-center justify-center gap-2 px-6 py-10 text-center", className)}>
      {icon && <div className="mb-1 rounded-full bg-surface-2 p-3 text-muted [&_svg]:size-5">{icon}</div>}
      <p className="text-sm font-medium">{title}</p>
      {children && <div className="max-w-sm text-[13px] text-muted">{children}</div>}
    </div>
  );
}

export function Skeleton({ className }: { className?: string }) {
  return <div className={cn("animate-pulse rounded-md bg-surface-2", className)} aria-hidden />;
}

export function Loading({ label = "Loading…", rows = 3 }: { label?: string; rows?: number }) {
  return (
    <div className="space-y-3 p-5" role="status" aria-label={label}>
      {Array.from({ length: rows }, (_, i) => (
        <div key={i} className="space-y-2">
          <Skeleton className="h-3.5 w-2/3" />
          <Skeleton className="h-3 w-1/3" />
        </div>
      ))}
    </div>
  );
}

export function Kbd({ children }: { children: ReactNode }) {
  return <kbd className="rounded border border-line bg-surface-2 px-1.5 font-sans text-[11px] text-muted">{children}</kbd>;
}

// ---- dialog --------------------------------------------------------------------------------------

/** A native modal <dialog>: focus trap, Escape and the backdrop come from the browser. */
export function Dialog({ open, onClose, title, description, children, footer, wide }: { open: boolean; onClose: () => void; title: ReactNode; description?: ReactNode; children: ReactNode; footer?: ReactNode; wide?: boolean }) {
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const d = ref.current;
    if (!d) return;
    if (open && !d.open) d.showModal();
    if (!open && d.open) d.close();
  }, [open]);
  return (
    <dialog
      ref={ref}
      onClose={onClose}
      onClick={(e) => e.target === ref.current && onClose()}
      className={cn("m-auto w-[calc(100%-2rem)] rounded-2xl border border-line bg-surface p-0 text-fg shadow-2xl", wide ? "max-w-2xl" : "max-w-lg")}
    >
      {open && (
        <div className="flex max-h-[85dvh] flex-col">
          <div className="flex items-start justify-between gap-4 border-b border-line px-5 py-4">
            <div className="min-w-0">
              <h2 className="text-base font-semibold tracking-tight">{title}</h2>
              {description && <div className="mt-1 text-[13px] text-muted">{description}</div>}
            </div>
            <IconButton label="Close" onClick={onClose} className="-mt-1 -mr-2">
              <X />
            </IconButton>
          </div>
          <div className="overflow-y-auto px-5 py-4">{children}</div>
          {footer && <div className="flex flex-wrap justify-end gap-2 border-t border-line px-5 py-3">{footer}</div>}
        </div>
      )}
    </dialog>
  );
}
