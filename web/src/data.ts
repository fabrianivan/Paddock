// Server data, cached and shared between pages (TanStack Query), kept live by the event stream.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useCallback, useMemo, useRef } from "react";
import { api } from "@/lib/api";
import { useEventStream } from "@/lib/sse";
import type { Accounts, Config, Job, Me, Preferences, PullRequest, Usage, WorkItem, WorkList, Workspace } from "@/lib/types";

export const useConfig = () => useQuery({ queryKey: ["config"], queryFn: () => api.get<Config>("/config"), staleTime: Infinity });
export const useMe = () => useQuery({ queryKey: ["me"], queryFn: () => api.get<Me>("/me"), refetchInterval: 60_000 });
export const useUsage = () => useQuery({ queryKey: ["usage"], queryFn: () => api.get<Usage>("/me/usage") });
export const usePrefs = () => useQuery({ queryKey: ["prefs"], queryFn: () => api.get<Preferences>("/me/preferences") });

export function useAccounts(enabled: boolean) {
  return useQuery({ queryKey: ["accounts"], queryFn: async () => (await api.get<Accounts>("/accounts")).providers, enabled, staleTime: 30_000 });
}

/** id (any case) -> company, from the config. */
export function useWorkspaces(): Map<string, Workspace> {
  const { data } = useConfig();
  return useMemo(() => new Map((data?.workspaces ?? []).map((w) => [w.id.toLowerCase(), w])), [data]);
}

export type WorkKind = "jira" | "issues" | "prs" | "reviews";
export const WORK_PATH: Record<WorkKind, string> = {
  jira: "/work/jira",
  issues: "/work/github/issues",
  prs: "/work/github/prs",
  reviews: "/work/github/reviews",
};
export const WORK_NOUN: Record<WorkKind, string> = { jira: "Jira tickets", issues: "GitHub issues", prs: "pull requests", reviews: "review requests" };

export function useWork<K extends WorkKind>(kind: K) {
  return useQuery({
    queryKey: ["work", kind],
    queryFn: () => api.get<WorkList<K extends "prs" | "reviews" ? PullRequest : WorkItem>>(`${WORK_PATH[kind]}?workspace=all`),
    refetchInterval: 120_000,
    staleTime: 30_000,
  });
}

/** Ask every work list to skip the server's short cache (the refresh button). */
export function useRefreshWork() {
  const qc = useQueryClient();
  return useCallback(async () => {
    await Promise.all(
      (Object.keys(WORK_PATH) as WorkKind[]).map(async (kind) => {
        const data = await api.get(`${WORK_PATH[kind]}?workspace=all&refresh=true`).catch(() => null);
        if (data) qc.setQueryData(["work", kind], data);
      }),
    );
  }, [qc]);
}

export const useJobs = () => useQuery({ queryKey: ["jobs"], queryFn: () => api.get<Job[]>("/jobs") });

/** Put a job we just received (from an action or the stream) into every cache that shows it. */
export function useUpsertJob() {
  const qc = useQueryClient();
  return useCallback(
    (job: Job) => {
      qc.setQueryData<Job[]>(["jobs"], (old) => {
        if (!old) return [job];
        const i = old.findIndex((j) => j.id === job.id);
        return i < 0 ? [job, ...old] : old.map((j) => (j.id === job.id ? job : j));
      });
    },
    [qc],
  );
}

/**
 * The global stream: every job you can see, as it changes. Calls `onChange(job, previous)` so
 * the app can tell you when something finishes.
 */
export function useLiveJobs(onChange?: (job: Job, prev: Job | undefined) => void) {
  const qc = useQueryClient();
  const upsert = useUpsertJob();
  const cb = useRef(onChange);
  cb.current = onChange;
  return useEventStream("/api/stream", {
    job: (job: Job) => {
      const prev = qc.getQueryData<Job[]>(["jobs"])?.find((j) => j.id === job.id);
      upsert(job);
      cb.current?.(job, prev);
    },
  });
}
