// mods/waiting.js
// A JavaScript mod is the same object a JSON mod holds. Hooks, key bindings
// and sidebar sections may be functions; everything else is plain data.
// Each function gets (subject, paddock): the event for a hook, or what is
// focused ({ pane, tab, workspace, session, cwd }) for a key or a sidebar
// section. paddock.call(method, params) is a JSON-RPC call to the daemon.
module.exports = {
  description: "Lists agents that wait for an answer, and opens the git log with a key",
  hooks: [
    {
      on: "pane.state_changed",
      when: { new: "blocked" },
      run: async (event, paddock) => {
        const pane = await paddock.call("pane.get", { pane: event.pane });
        console.error(`${pane.title} is waiting: ${event.new.message ?? ""}`);
      },
    },
  ],
  keybindings: {
    "prefix G": async function openGitLog(focus, paddock) {
      await paddock.call("pane.split", { pane: focus.pane, direction: "down", command: ["git", "log", "--oneline"] });
    },
  },
  sidebar: [
    {
      title: "Waiting",
      interval_ms: 2000,
      // The returned text is what the section shows.
      command: async (focus, paddock) => {
        const { agents } = await paddock.call("agent.list", {});
        const waiting = agents.filter((a) => a.state.state === "blocked").map((a) => a.name);
        return waiting.length ? waiting.join("\n") : "nobody";
      },
    },
  ],
  theme: { colors: { accent: "magenta" } },
};
