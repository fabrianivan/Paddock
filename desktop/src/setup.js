// The first-run screen: where is the team's alchemica? (The only page with access to the app.)
const invoke = (cmd, args) => window.__TAURI__.core.invoke(cmd, args);
const form = document.getElementById("form");
const input = document.getElementById("address");
const error = document.getElementById("error");
const go = document.getElementById("go");

invoke("current_server").then((s) => {
  if (s) input.value = s.replace(/\/$/, "");
});

form.addEventListener("submit", async (e) => {
  e.preventDefault();
  error.hidden = true;
  go.disabled = true;
  go.textContent = "Connecting…";
  try {
    await invoke("set_server", { address: input.value });
  } catch (err) {
    error.textContent = String(err);
    error.hidden = false;
    go.disabled = false;
    go.textContent = "Connect";
  }
});
