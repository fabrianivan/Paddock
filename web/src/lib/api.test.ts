import { afterEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, session } from "./api";

afterEach(() => vi.restoreAllMocks());

describe("api", () => {
  it("sends the CSRF header and the session cookie", async () => {
    const fetch = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify({ ok: true }), { status: 200 }));
    await api.post("/jobs/1/approve");
    const [url, init] = fetch.mock.calls[0];
    expect(url).toBe("/api/jobs/1/approve");
    expect((init!.headers as Record<string, string>)["X-Alchemica"]).toBe("1");
    expect(init!.credentials).toBe("same-origin");
  });
  it("turns refusals into errors with the server's reason", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify({ detail: "Your monthly budget is used up" }), { status: 402 }));
    await expect(api.get("/jobs")).rejects.toMatchObject({ status: 402, message: "Your monthly budget is used up" });
  });
  it("sends you to sign in when the session ended", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response("{}", { status: 401 }));
    const signedOut = vi.spyOn(session, "onSignedOut").mockImplementation(() => {});
    await expect(api.get("/me")).rejects.toBeInstanceOf(ApiError);
    expect(signedOut).toHaveBeenCalled();
  });
  it("marks network failures as offline", async () => {
    vi.spyOn(globalThis, "fetch").mockRejectedValue(new TypeError("Failed to fetch"));
    await expect(api.get("/me")).rejects.toMatchObject({ offline: true });
  });
});
