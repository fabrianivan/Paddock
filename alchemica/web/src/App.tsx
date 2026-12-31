import { useEffect } from "react";
import { Card, Empty, Spinner } from "./components/ui";
import { useConfig, useMe } from "./data";
import { session } from "./lib/api";
import { navigate, useLocation } from "./lib/router";
import { Admin } from "./pages/Admin";
import { Dashboard } from "./pages/Dashboard";
import { Settings } from "./pages/Settings";

export function App() {
  const { pathname, hash } = useLocation();
  const config = useConfig();
  const me = useMe();

  // links from before (Slack messages, bookmarks): /#job=<id> and /admin#people
  useEffect(() => {
    const m = hash.match(/^job=([0-9a-f]+)$/);
    if (pathname === "/" && m) navigate(`/jobs/${m[1]}`, { replace: true });
  }, [pathname, hash]);

  useEffect(() => {
    // personal mode has no sign-in page: a 401 there means the access token is missing
    if (config.data?.mode === "personal") session.onSignedOut = () => window.location.reload();
  }, [config.data?.mode]);

  if (config.isError || me.isError) {
    const err = (config.error || me.error) as Error;
    return (
      <div className="grid min-h-dvh place-items-center p-4">
        <Card className="w-full max-w-md">
          <Empty title="alchemica couldn't load">{err.message}</Empty>
        </Card>
      </div>
    );
  }
  if (!config.data || !me.data) {
    return (
      <div className="grid min-h-dvh place-items-center" role="status" aria-label="Loading">
        <Spinner className="size-6" />
      </div>
    );
  }
  if (pathname === "/settings") return <Settings />;
  if (pathname.startsWith("/admin")) return <Admin />;
  return <Dashboard />;
}
