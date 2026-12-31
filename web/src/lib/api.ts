// The one way the app talks to alchemica. Every request is same-origin with the session cookie,
// and carries X-Alchemica (the server refuses state changes without it: a simple CSRF guard).

export class ApiError extends Error {
  status: number;
  offline: boolean;
  constructor(message: string, status = 0, offline = false) {
    super(message);
    this.status = status;
    this.offline = offline;
  }
}

type Listener = (offline: boolean) => void;
const listeners = new Set<Listener>();
let offline = false;

export function onConnectionChange(fn: Listener): () => void {
  listeners.add(fn);
  return () => listeners.delete(fn);
}

function setOffline(value: boolean) {
  if (offline === value) return;
  offline = value;
  listeners.forEach((fn) => fn(value));
}

/** What to do when the session has ended. The app sets it once it knows the mode. */
export const session = { onSignedOut: () => window.location.assign("/") };

export async function request<T>(url: string, init: RequestInit = {}): Promise<T> {
  let r: Response;
  try {
    r = await fetch(url, {
      credentials: "same-origin",
      ...init,
      headers: { "Content-Type": "application/json", "X-Alchemica": "1", ...(init.headers || {}) },
    });
  } catch {
    setOffline(true);
    throw new ApiError("Can't reach alchemica right now.", 0, true);
  }
  setOffline(false);
  const body = await r.json().catch(() => ({}));
  if (r.status === 401) {
    session.onSignedOut();
    throw new ApiError(body.detail || "Please sign in again.", 401);
  }
  if (!r.ok) {
    const detail = typeof body.detail === "string" ? body.detail : body.error || r.statusText || "Something went wrong";
    throw new ApiError(detail, r.status);
  }
  return body as T;
}

export const api = {
  get: <T>(path: string) => request<T>(`/api${path}`),
  post: <T>(path: string, data?: unknown) => request<T>(`/api${path}`, { method: "POST", body: JSON.stringify(data ?? {}) }),
  put: <T>(path: string, data?: unknown) => request<T>(`/api${path}`, { method: "PUT", body: JSON.stringify(data ?? {}) }),
};

/** POST to a non-API route (sign-out, disconnect). */
export async function postForm(url: string): Promise<boolean> {
  try {
    const r = await fetch(url, { method: "POST", credentials: "same-origin", headers: { "X-Alchemica": "1" } });
    return r.ok;
  } catch {
    return false;
  }
}
