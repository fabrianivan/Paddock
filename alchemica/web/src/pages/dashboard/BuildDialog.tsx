import { Hammer } from "lucide-react";
import { useEffect, useState, type FormEvent } from "react";
import { useConfig, useUpsertJob, useWorkspaces } from "@/data";
import { api } from "@/lib/api";
import type { Job, WorkItem } from "@/lib/types";
import { Button, Dialog, Field, Input, Textarea } from "@/components/ui";
import { useToast } from "@/components/toast";

export function BuildDialog({ item, onClose, onStarted }: { item: WorkItem | null; onClose: () => void; onStarted: (job: Job) => void }) {
  const { data: config } = useConfig();
  const ws = useWorkspaces().get((item?.workspace || "").toLowerCase());
  const upsert = useUpsertJob();
  const toast = useToast();
  const [repo, setRepo] = useState("");
  const [base, setBase] = useState("");
  const [instructions, setInstructions] = useState("");
  const [autoPublish, setAutoPublish] = useState(false);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (!item) return;
    setRepo(item.repo || "");
    setBase("");
    setInstructions("");
    setAutoPublish(Boolean(config?.auto_publish));
  }, [item, config?.auto_publish]);

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!item) return;
    setBusy(true);
    try {
      const job = await api.post<Job>("/jobs", {
        source: item.source,
        ref: item.key,
        workspace: item.workspace,
        repo: repo.trim() || null,
        base_branch: base.trim() || null,
        instructions,
        auto_publish: autoPublish,
      });
      upsert(job);
      toast(`Started job ${job.id} for ${item.key}`, "ok");
      onStarted(job);
      onClose();
    } catch (err) {
      toast((err as Error).message, "bad");
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog
      open={Boolean(item)}
      onClose={onClose}
      title={<>Build {item?.key}</>}
      description={
        <>
          {ws?.name && <span className="font-medium text-fg">{ws.name}</span>} {item?.title}
        </>
      }
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" type="submit" form="build-form" busy={busy}>
            <Hammer aria-hidden /> Start the job
          </Button>
        </>
      }
    >
      <form id="build-form" onSubmit={submit} className="grid gap-4">
        <Field label="Repository" htmlFor="bd-repo" hint="owner/name, or a name in the company's GitHub org. Empty: the company's mapping decides.">
          <Input id="bd-repo" value={repo} onChange={(e) => setRepo(e.target.value)} placeholder="e.g. web-app" autoComplete="off" />
        </Field>
        <Field label="Base branch" htmlFor="bd-base" hint="Empty: the repository's default branch.">
          <Input id="bd-base" value={base} onChange={(e) => setBase(e.target.value)} placeholder="main" autoComplete="off" />
        </Field>
        <Field label="Extra instructions" htmlFor="bd-instr" hint="Anything the ticket doesn't say: constraints, files to look at, how to test.">
          <Textarea id="bd-instr" rows={4} value={instructions} onChange={(e) => setInstructions(e.target.value)} />
        </Field>
        <label className="flex items-start gap-2.5 text-sm">
          <input type="checkbox" className="mt-0.5 size-4 accent-[var(--accent)]" checked={autoPublish} onChange={(e) => setAutoPublish(e.target.checked)} />
          <span>
            Publish without asking me
            <span className="block text-[13px] text-muted">Push and open the pull request as soon as checks pass. Off: the job waits for your approval.</span>
          </span>
        </label>
      </form>
    </Dialog>
  );
}
