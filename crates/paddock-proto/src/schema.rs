//! Machine-readable description of the API, generated from the Rust types.

use crate::{catalog, ErrorKind, Event, PROTOCOL_VERSION};
use schemars::generate::SchemaSettings;
use serde_json::{json, Map, Value};

/// The API as an OpenRPC 1.3 document. Checked in as `schema/openrpc.json`
/// and served by the `api.schema` method.
pub fn openrpc() -> Value {
    let settings = SchemaSettings::draft07().with(|s| {
        s.definitions_path = "/components/schemas".into();
    });
    let mut generator = settings.into_generator();
    let docs = catalog(&mut generator);
    let event_schema = generator.subschema_for::<Event>();
    let _ = generator.subschema_for::<ErrorKind>();
    let definitions = generator.take_definitions(true);

    let methods: Vec<Value> = docs
        .iter()
        .map(|doc| {
            json!({
                "name": doc.name,
                "summary": doc.summary,
                "tags": [{ "name": doc.name.split('.').next().unwrap_or("") }],
                "paramStructure": "by-name",
                "params": expand_params(doc.params.as_value(), &definitions),
                "result": { "name": "result", "schema": doc.result.as_value() },
            })
        })
        .collect();

    let errors: Vec<Value> = ErrorKind::ALL
        .iter()
        .map(|k| json!({ "code": k.code(), "message": k.as_str() }))
        .collect();

    json!({
        "openrpc": "1.3.2",
        "info": {
            "title": "paddock core-server",
            "version": env!("CARGO_PKG_VERSION"),
            "description": "Local JSON-RPC 2.0 API of the paddock daemon. One JSON object per line over a Unix domain socket (Windows: named pipe). The socket path is in $PADDOCK_SOCKET inside every pane.",
            "license": { "name": "Apache-2.0" },
        },
        "x-protocol-version": PROTOCOL_VERSION,
        "x-transport": {
            "framing": "newline-delimited JSON, UTF-8",
            "unix": "$PADDOCK_SOCKET, else $XDG_RUNTIME_DIR/paddock/core-server.sock, else /tmp/paddock-<uid>/core-server.sock",
            "windows": "\\\\.\\pipe\\paddock-core-server-<user>",
            "notifications": "a request without an id gets no response; batches are not supported",
        },
        "methods": methods,
        "x-notifications": [{
            "name": crate::EVENT_METHOD,
            "summary": "Pushed by the daemon after events.subscribe. `params` is one Event.",
            "params": event_schema.as_value(),
        }],
        "x-errors": errors,
        "components": { "schemas": Value::Object(definitions) },
    })
}

/// OpenRPC wants one descriptor per named parameter, so the fields of the
/// params struct are listed individually.
fn expand_params(schema: &Value, definitions: &Map<String, Value>) -> Vec<Value> {
    let resolved = match schema.get("$ref").and_then(Value::as_str) {
        Some(reference) => {
            let name = reference.rsplit('/').next().unwrap_or("");
            definitions.get(name).unwrap_or(schema)
        }
        None => schema,
    };
    let required: Vec<&str> = resolved
        .get("required")
        .and_then(Value::as_array)
        .map(|a| a.iter().filter_map(Value::as_str).collect())
        .unwrap_or_default();
    let Some(properties) = resolved.get("properties").and_then(Value::as_object) else {
        return Vec::new();
    };
    properties
        .iter()
        .map(|(name, prop)| {
            let mut descriptor = Map::new();
            descriptor.insert("name".into(), json!(name));
            if let Some(description) = prop.get("description") {
                descriptor.insert("description".into(), description.clone());
            }
            descriptor.insert("required".into(), json!(required.contains(&name.as_str())));
            descriptor.insert("schema".into(), prop.clone());
            Value::Object(descriptor)
        })
        .collect()
}

/// A Markdown reference of the same information, for people.
pub fn markdown() -> String {
    let doc = openrpc();
    let mut out = String::new();
    out.push_str("# paddock JSON-RPC API\n\n");
    out.push_str("Generated from `crates/paddock-proto`. Do not edit by hand: run `agent-ctl api schema --markdown`.\n\n");
    out.push_str("One JSON object per line. Example:\n\n```json\n");
    out.push_str("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"pane.split\",\"params\":{\"pane\":\"p1\",\"direction\":\"right\"}}\n");
    out.push_str("{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"id\":\"p2\",\"tab\":\"t1\", \"...\":\"...\"}}\n```\n\n");
    let mut group = String::new();
    for method in doc["methods"].as_array().into_iter().flatten() {
        let name = method["name"].as_str().unwrap_or("");
        let prefix = name.split('.').next().unwrap_or("");
        if prefix != group {
            group = prefix.to_string();
            out.push_str(&format!("## {group}\n\n"));
        }
        out.push_str(&format!("### `{name}`\n\n{}\n\n", method["summary"].as_str().unwrap_or("")));
        let params = method["params"].as_array().cloned().unwrap_or_default();
        if params.is_empty() {
            out.push_str("No parameters.\n\n");
        } else {
            out.push_str("| Parameter | Type | Required | Description |\n| --- | --- | --- | --- |\n");
            for p in &params {
                out.push_str(&format!(
                    "| `{}` | {} | {} | {} |\n",
                    p["name"].as_str().unwrap_or(""),
                    type_label(&p["schema"]),
                    if p["required"].as_bool().unwrap_or(false) { "yes" } else { "" },
                    p["description"].as_str().unwrap_or("").replace('\n', " ").replace('|', "\\|"),
                ));
            }
            out.push('\n');
        }
        out.push_str(&format!("Returns: {}\n\n", type_label(&method["result"]["schema"])));
    }
    out.push_str("## Events\n\nSent as `{\"jsonrpc\":\"2.0\",\"method\":\"event\",\"params\":{...}}` after `events.subscribe`.\n\n");
    if let Some(variants) = doc["components"]["schemas"]["Event"]["oneOf"].as_array() {
        out.push_str("| Type | Fields | Description |\n| --- | --- | --- |\n");
        for v in variants {
            let ty = v["properties"]["type"]["const"]
                .as_str()
                .or_else(|| v["properties"]["type"]["enum"][0].as_str())
                .unwrap_or("");
            let fields: Vec<String> = v["properties"]
                .as_object()
                .map(|o| o.keys().filter(|k| *k != "type").map(|k| format!("`{k}`")).collect())
                .unwrap_or_default();
            out.push_str(&format!(
                "| `{ty}` | {} | {} |\n",
                fields.join(", "),
                v["description"].as_str().unwrap_or("").replace('\n', " ")
            ));
        }
        out.push('\n');
    }
    out.push_str("## Errors\n\n| Code | Kind |\n| --- | --- |\n");
    for e in doc["x-errors"].as_array().into_iter().flatten() {
        out.push_str(&format!("| {} | `{}` |\n", e["code"], e["message"].as_str().unwrap_or("")));
    }
    out
}

fn type_label(schema: &Value) -> String {
    if let Some(reference) = schema.get("$ref").and_then(Value::as_str) {
        return format!("`{}`", reference.rsplit('/').next().unwrap_or(""));
    }
    if let Some(any) = schema.get("anyOf").and_then(Value::as_array) {
        let parts: Vec<String> =
            any.iter().map(type_label).filter(|s| s != "null").collect();
        return parts.join(" or ");
    }
    match schema.get("type") {
        Some(Value::String(t)) if t == "array" => format!("array of {}", type_label(&schema["items"])),
        Some(Value::String(t)) => t.clone(),
        Some(Value::Array(types)) => types
            .iter()
            .filter_map(Value::as_str)
            .filter(|t| *t != "null")
            .map(|t| if t == "array" { format!("array of {}", type_label(&schema["items"])) } else { t.to_string() })
            .collect::<Vec<_>>()
            .join(" or "),
        _ => "any".into(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn document_lists_every_method_once() {
        let doc = openrpc();
        let names: Vec<&str> =
            doc["methods"].as_array().unwrap().iter().map(|m| m["name"].as_str().unwrap()).collect();
        assert_eq!(names, crate::METHOD_NAMES);
        let mut sorted = names.clone();
        sorted.sort_unstable();
        sorted.dedup();
        assert_eq!(sorted.len(), names.len(), "duplicate method name");
    }

    #[test]
    fn refs_resolve() {
        let doc = openrpc();
        let text = doc.to_string();
        let schemas = doc["components"]["schemas"].as_object().unwrap();
        for part in text.split("#/components/schemas/").skip(1) {
            let name: String = part.chars().take_while(|c| *c != '"').collect();
            assert!(schemas.contains_key(&name), "dangling $ref to {name}");
        }
    }

    #[test]
    fn split_params_are_expanded() {
        let doc = openrpc();
        let split = doc["methods"].as_array().unwrap().iter().find(|m| m["name"] == "pane.split").unwrap();
        let params = split["params"].as_array().unwrap();
        let direction = params.iter().find(|p| p["name"] == "direction").unwrap();
        assert_eq!(direction["required"], true);
        assert!(params.iter().any(|p| p["name"] == "pane" && p["required"] == false));
    }
}
