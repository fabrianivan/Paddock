//! alchemica's desktop app: one window onto your team's alchemica server.
//!
//! - Pages from the server load in the window, with no access to the app's native side (no
//!   capability lists a remote URL). Links to anywhere else open in your default browser.
//! - Signing in happens in your browser: Google and others refuse to sign people in inside an
//!   app's embedded window. The window asks the server for a sign-in (keeping a secret cookie),
//!   the browser signs in, and the server hands a one-time code back through `alchemica://`,
//!   which only this window can redeem.
//! - The server's address is asked for on first run, and can be changed from the menu.

use std::{fs, path::PathBuf, sync::Mutex};

use serde::{Deserialize, Serialize};
use tauri::{
    menu::{Menu, MenuItem, PredefinedMenuItem, Submenu},
    AppHandle, Manager, Url, WebviewUrl, WebviewWindowBuilder,
};
use tauri_plugin_deep_link::DeepLinkExt;
use tauri_plugin_opener::OpenerExt;

const WINDOW: &str = "main";

#[derive(Default)]
struct AppState {
    server: Mutex<Option<Url>>,
}

#[derive(Default, Serialize, Deserialize)]
struct Saved {
    server: Option<String>,
}

fn settings_file(app: &AppHandle) -> Option<PathBuf> {
    app.path().app_config_dir().ok().map(|d| d.join("settings.json"))
}

fn load_server(app: &AppHandle) -> Option<Url> {
    let text = fs::read_to_string(settings_file(app)?).ok()?;
    let saved: Saved = serde_json::from_str(&text).ok()?;
    parse_server(&saved.server?).ok()
}

fn save_server(app: &AppHandle, url: &Url) -> Result<(), String> {
    let path = settings_file(app).ok_or("no settings folder")?;
    if let Some(dir) = path.parent() {
        fs::create_dir_all(dir).map_err(|e| e.to_string())?;
    }
    let text = serde_json::to_string_pretty(&Saved { server: Some(url.to_string()) }).map_err(|e| e.to_string())?;
    fs::write(path, text).map_err(|e| e.to_string())
}

/// The server's origin: https, or http for this computer only (trying it out locally).
fn parse_server(input: &str) -> Result<Url, String> {
    let text = input.trim();
    let text = if text.contains("://") { text.to_string() } else { format!("https://{text}") };
    let url = Url::parse(&text).map_err(|_| "That isn't a web address.".to_string())?;
    let host = url.host_str().ok_or("That address has no host name.")?.to_string();
    let local = host == "localhost" || host == "127.0.0.1";
    if !(url.scheme() == "https" || (url.scheme() == "http" && local)) {
        return Err("Use an https:// address (plain http only works for this computer).".into());
    }
    let origin = match url.port() {
        Some(port) => format!("{}://{}:{}/", url.scheme(), host, port),
        None => format!("{}://{}/", url.scheme(), host),
    };
    Url::parse(&origin).map_err(|e| e.to_string())
}

fn same_origin(a: &Url, b: &Url) -> bool {
    a.scheme() == b.scheme() && a.host_str() == b.host_str() && a.port_or_known_default() == b.port_or_known_default()
}

fn server(app: &AppHandle) -> Option<Url> {
    app.state::<AppState>().server.lock().ok()?.clone()
}

fn go(app: &AppHandle, url: Url) {
    if let Some(w) = app.get_webview_window(WINDOW) {
        let _ = w.navigate(url);
        let _ = w.unminimize();
        let _ = w.set_focus();
    }
}

fn first_run_page() -> Url {
    // the bundled page, wherever this platform serves it from
    #[cfg(any(target_os = "windows", target_os = "android"))]
    let base = "http://tauri.localhost/index.html";
    #[cfg(not(any(target_os = "windows", target_os = "android")))]
    let base = "tauri://localhost/index.html";
    Url::parse(base).expect("valid url")
}

/// `alchemica://signed-in?code=…`: finish signing in, in this window.
fn handle_link(app: &AppHandle, link: &Url) {
    if link.scheme() != "alchemica" || link.host_str() != Some("signed-in") {
        return;
    }
    let Some(code) = link.query_pairs().find(|(k, _)| k == "code").map(|(_, v)| v.to_string()) else { return };
    if code.len() < 20 || code.len() > 100 || !code.chars().all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_') {
        return;
    }
    // the code goes to the server we already know, never to one named in the link
    let Some(base) = server(app) else { return };
    if let Ok(mut claim) = base.join("/auth/desktop/claim") {
        claim.query_pairs_mut().append_pair("code", &code);
        go(app, claim);
    }
}

#[tauri::command]
fn current_server(app: AppHandle) -> Option<String> {
    server(&app).map(|u| u.to_string())
}

#[tauri::command]
fn set_server(app: AppHandle, address: String) -> Result<String, String> {
    let url = parse_server(&address)?;
    save_server(&app, &url)?;
    *app.state::<AppState>().server.lock().map_err(|e| e.to_string())? = Some(url.clone());
    go(&app, url.clone());
    Ok(url.to_string())
}

fn user_agent() -> String {
    // the web app reads "alchemica-desktop" to leave out what an app window can't do (install, Web Push)
    #[cfg(target_os = "macos")]
    let base = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15";
    #[cfg(target_os = "windows")]
    let base = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 Edg/131.0.0.0";
    #[cfg(not(any(target_os = "macos", target_os = "windows")))]
    let base = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/605.1.15 (KHTML, like Gecko)";
    format!("{base} alchemica-desktop/{}", env!("CARGO_PKG_VERSION"))
}

fn menu(app: &AppHandle) -> tauri::Result<Menu<tauri::Wry>> {
    let change = MenuItem::with_id(app, "change-server", "Change server…", true, None::<&str>)?;
    let reload = MenuItem::with_id(app, "reload", "Reload", true, Some("CmdOrCtrl+R"))?;
    let home = MenuItem::with_id(app, "home", "Dashboard", true, Some("CmdOrCtrl+Shift+H"))?;
    let app_menu = Submenu::with_items(
        app,
        "alchemica",
        true,
        &[
            &PredefinedMenuItem::about(app, Some("About alchemica"), None)?,
            &PredefinedMenuItem::separator(app)?,
            &change,
            &PredefinedMenuItem::separator(app)?,
            &PredefinedMenuItem::hide(app, None)?,
            &PredefinedMenuItem::hide_others(app, None)?,
            &PredefinedMenuItem::separator(app)?,
            &PredefinedMenuItem::quit(app, None)?,
        ],
    )?;
    // copy and paste in the window need the standard Edit menu (macOS)
    let edit = Submenu::with_items(
        app,
        "Edit",
        true,
        &[
            &PredefinedMenuItem::undo(app, None)?,
            &PredefinedMenuItem::redo(app, None)?,
            &PredefinedMenuItem::separator(app)?,
            &PredefinedMenuItem::cut(app, None)?,
            &PredefinedMenuItem::copy(app, None)?,
            &PredefinedMenuItem::paste(app, None)?,
            &PredefinedMenuItem::select_all(app, None)?,
        ],
    )?;
    let view = Submenu::with_items(app, "View", true, &[&home, &reload, &PredefinedMenuItem::fullscreen(app, None)?])?;
    let window = Submenu::with_items(
        app,
        "Window",
        true,
        &[&PredefinedMenuItem::minimize(app, None)?, &PredefinedMenuItem::maximize(app, None)?, &PredefinedMenuItem::close_window(app, None)?],
    )?;
    Menu::with_items(app, &[&app_menu, &edit, &view, &window])
}

#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    tauri::Builder::default()
        // a second launch (or an alchemica:// link on Windows/Linux) goes to the running app
        .plugin(tauri_plugin_single_instance::init(|app, _argv, _cwd| {
            if let Some(w) = app.get_webview_window(WINDOW) {
                let _ = w.unminimize();
                let _ = w.set_focus();
            }
        }))
        .plugin(tauri_plugin_deep_link::init())
        .plugin(tauri_plugin_opener::init())
        .plugin(tauri_plugin_window_state::Builder::default().build())
        .manage(AppState::default())
        .invoke_handler(tauri::generate_handler![current_server, set_server])
        .setup(|app| {
            let handle = app.handle().clone();
            let saved = load_server(&handle);
            *app.state::<AppState>().server.lock().expect("state") = saved.clone();

            let start = match &saved {
                Some(url) => WebviewUrl::External(url.clone()),
                None => WebviewUrl::App("index.html".into()),
            };
            let nav = handle.clone();
            WebviewWindowBuilder::new(app, WINDOW, start)
                .title("alchemica")
                .inner_size(1280.0, 840.0)
                .min_inner_size(380.0, 560.0)
                .user_agent(&user_agent())
                .on_navigation(move |url| {
                    // the app's own pages (the first-run screen)
                    if matches!(url.scheme(), "tauri" | "about" | "data") || url.host_str() == Some("tauri.localhost") {
                        return true;
                    }
                    if let Some(base) = server(&nav) {
                        if same_origin(url, &base) {
                            match url.path() {
                                // "Sign in" inside the window: do it the desktop way instead
                                "/auth/login" => {
                                    if let Ok(start) = base.join("/auth/desktop/start") {
                                        let h = nav.clone();
                                        tauri::async_runtime::spawn(async move { go(&h, start) });
                                    }
                                    return false;
                                }
                                // the sign-in itself happens in the browser
                                "/auth/desktop/browser" => {
                                    let _ = nav.opener().open_url(url.as_str(), None::<&str>);
                                    return false;
                                }
                                _ => return true,
                            }
                        }
                    }
                    if matches!(url.scheme(), "http" | "https" | "mailto") {
                        let _ = nav.opener().open_url(url.as_str(), None::<&str>);
                    }
                    false
                })
                .build()?;

            app.set_menu(menu(&handle)?)?;
            app.on_menu_event(|app, event| match event.id().as_ref() {
                "change-server" => go(app, first_run_page()),
                "reload" => {
                    if let (Some(w), Some(base)) = (app.get_webview_window(WINDOW), server(app)) {
                        let url = w.url().ok().filter(|u| same_origin(u, &base)).unwrap_or(base);
                        let _ = w.navigate(url);
                    }
                }
                "home" => {
                    if let Some(base) = server(app) {
                        go(app, base);
                    }
                }
                _ => {}
            });

            // alchemica:// links: when the app is running, and the one that started it
            let links = handle.clone();
            app.deep_link().on_open_url(move |event| {
                for url in event.urls() {
                    handle_link(&links, &url);
                }
            });
            if let Ok(Some(urls)) = app.deep_link().get_current() {
                for url in urls {
                    handle_link(&handle, &url);
                }
            }
            #[cfg(any(target_os = "windows", target_os = "linux"))]
            {
                let _ = app.deep_link().register_all();
            }
            Ok(())
        })
        .run(tauri::generate_context!())
        .expect("error while running alchemica");
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn server_addresses() {
        assert_eq!(parse_server("alchemica.example.com").unwrap().as_str(), "https://alchemica.example.com/");
        assert_eq!(parse_server("https://alchemica.example.com/settings?x=1").unwrap().as_str(), "https://alchemica.example.com/");
        assert_eq!(parse_server("http://localhost:21399").unwrap().as_str(), "http://localhost:21399/");
        assert!(parse_server("http://alchemica.example.com").is_err());
        assert!(parse_server("javascript:alert(1)").is_err());
    }

    #[test]
    fn origins() {
        let a = Url::parse("https://a.example/").unwrap();
        assert!(same_origin(&Url::parse("https://a.example/settings").unwrap(), &a));
        assert!(!same_origin(&Url::parse("https://a.example.evil.com/").unwrap(), &a));
        assert!(!same_origin(&Url::parse("http://a.example/").unwrap(), &a));
    }
}
