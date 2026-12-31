// Admin: spend and budgets, people, every job, the audit log, integrations. Company admins see
// their companies; group admins see everything and set budgets.
import { useEffect } from "react";
import { PageShell } from "@/components/AppShell";
import { Segmented } from "@/components/ui";
import { useConfig, useMe } from "@/data";
import { useDocumentTitle } from "@/lib/hooks";
import { navigate, useLocation } from "@/lib/router";
import { Audit } from "./admin/Audit";
import { Integrations } from "./admin/Integrations";
import { Jobs } from "./admin/Jobs";
import { People } from "./admin/People";
import { Spend } from "./admin/Spend";

const TABS = [
  { value: "spend", label: "Spend & budgets" },
  { value: "people", label: "People" },
  { value: "jobs", label: "Jobs" },
  { value: "audit", label: "Audit log" },
  { value: "integrations", label: "Integrations" },
] as const;
type Tab = (typeof TABS)[number]["value"];

export function Admin() {
  const { data: me } = useMe();
  const { data: config } = useConfig();
  const { pathname, hash } = useLocation();
  useDocumentTitle(config && `Admin · ${config.title}`);
  const fromPath = pathname.split("/")[2] as Tab | undefined;
  const tab: Tab = TABS.some((t) => t.value === fromPath) ? fromPath! : "spend";

  useEffect(() => {
    if (pathname === "/admin" && TABS.some((t) => t.value === hash)) navigate(`/admin/${hash}`, { replace: true }); // old links: /admin#people
  }, [pathname, hash]);

  useEffect(() => {
    if (me && !me.is_admin) navigate("/", { replace: true });
  }, [me]);

  const groupView = Boolean(me?.user.is_group_admin) || me?.mode === "personal";
  return (
    <PageShell>
      <main id="main" className="mx-auto max-w-[1400px] space-y-5 px-4 py-6 sm:px-6">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <h1 className="text-xl font-semibold tracking-tight">Admin</h1>
          <Segmented label="Admin sections" value={tab} onChange={(t) => navigate(`/admin/${t}`)} items={TABS.map((t) => ({ ...t }))} className="max-w-full" />
        </div>
        {tab === "spend" && <Spend />}
        {tab === "people" && <People groupView={groupView} />}
        {tab === "jobs" && <Jobs />}
        {tab === "audit" && <Audit groupView={groupView} />}
        {tab === "integrations" && <Integrations />}
      </main>
    </PageShell>
  );
}
