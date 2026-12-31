# alchemica desktop app

A window onto your team's alchemica server, for Mac and Windows (Tauri 2).

- **First run:** it asks for the server's address (e.g. `alchemica.your-group.com`). Change it
  later from the alchemica menu → *Change server…*.
- **Signing in** happens in your default browser (Google and Microsoft don't allow signing in
  inside an app's window). The browser hands a one-time code back to the app through an
  `alchemica://` link, and only this window can use it.
- **Pages from the server get no access** to your computer through the app; links to other
  sites open in your browser.

## Build

```bash
npm ci
npm run build            # → src-tauri/target/release/bundle/dmg/alchemica_<version>_<arch>.dmg (Mac)
```

Windows installers (`.msi`, `.exe`) are built by the *Desktop app* GitHub Actions workflow
(`.github/workflows/desktop.yml`), or with `npm run build` on a Windows PC.

Icons come from `src-tauri/app-icon.png` (`npm run icons`), which `web/scripts/icons.mjs`
renders from the logo.

## Unsigned builds

Without a signing certificate, macOS says the app is from an unidentified developer: right-click
it in Applications → **Open** → **Open** (once). Windows SmartScreen: **More info → Run anyway**.
For people outside the core team, sign and notarize (see the workflow's comments).

## Try it against the demo

Run the group demo (`python dev/demo_group.py .` from the repository root), install the app
into /Applications (macOS only handles `alchemica://` links for installed apps), open it and
enter `http://localhost:21399`.
