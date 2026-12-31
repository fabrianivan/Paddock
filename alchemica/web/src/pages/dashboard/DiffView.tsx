// The job's changes, file by file. The patch is untrusted text: rendered as text, line by line.
import { ChevronRight, FileDiff } from "lucide-react";
import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { cn } from "@/lib/format";
import { Empty, Loading } from "@/components/ui";

interface FilePatch {
  name: string;
  lines: string[];
  added: number;
  removed: number;
}

export function splitPatch(patch: string): FilePatch[] {
  const files: FilePatch[] = [];
  let cur: FilePatch | null = null;
  for (const line of patch.split("\n")) {
    if (line.startsWith("diff --git")) {
      const m = line.match(/ b\/(.+)$/);
      cur = { name: m ? m[1] : line.slice(11), lines: [], added: 0, removed: 0 };
      files.push(cur);
      continue;
    }
    if (!cur) {
      cur = { name: "changes", lines: [], added: 0, removed: 0 };
      files.push(cur);
    }
    if (/^(index |--- |\+\+\+ |new file mode|deleted file mode|similarity index|rename (from|to))/.test(line)) continue;
    if (line.startsWith("+")) cur.added++;
    else if (line.startsWith("-")) cur.removed++;
    cur.lines.push(line);
  }
  return files;
}

function lineClass(line: string) {
  if (line.startsWith("@@")) return "bg-diff-hunk text-info";
  if (line.startsWith("+")) return "bg-diff-add";
  if (line.startsWith("-")) return "bg-diff-del";
  return "";
}

export function DiffView({ jobId }: { jobId: string }) {
  const { data, isPending, error } = useQuery({ queryKey: ["diff", jobId], queryFn: () => api.get<{ patch: string }>(`/jobs/${jobId}/diff`), staleTime: 10_000 });
  if (isPending) return <Loading label="Loading the diff" rows={4} />;
  if (error) return <p className="px-1 py-4 text-[13px] text-bad">{(error as Error).message}</p>;
  if (!data?.patch) return <Empty icon={<FileDiff />} title="No changes yet" />;
  const files = splitPatch(data.patch);
  return (
    <div className="space-y-2">
      <p className="text-[13px] text-muted">
        {files.length} file{files.length === 1 ? "" : "s"} changed · <span className="text-ok">+{files.reduce((a, f) => a + f.added, 0)}</span>{" "}
        <span className="text-bad">−{files.reduce((a, f) => a + f.removed, 0)}</span>
      </p>
      {files.map((f) => (
        <details key={f.name} open={files.length <= 6} className="group overflow-hidden rounded-lg border border-line">
          <summary className="flex cursor-pointer list-none items-center gap-2 bg-surface-2/70 px-3 py-2 text-[13px] select-none [&::-webkit-details-marker]:hidden">
            <ChevronRight className="size-3.5 shrink-0 text-muted transition-transform group-open:rotate-90" aria-hidden />
            <span className="min-w-0 flex-1 truncate font-mono text-xs font-medium" title={f.name}>{f.name}</span>
            <span className="shrink-0 font-mono text-xs text-ok">+{f.added}</span>
            <span className="shrink-0 font-mono text-xs text-bad">−{f.removed}</span>
          </summary>
          <div className="max-h-[32rem] overflow-auto scroll-thin">
            <pre className="min-w-max font-mono text-[12px] leading-5">
              {f.lines.map((line, i) => (
                <div key={i} className={cn("px-3", lineClass(line))}>
                  {line || " "}
                </div>
              ))}
            </pre>
          </div>
        </details>
      ))}
    </div>
  );
}
