import { InputHint, problem, type MeliMessage } from "./problems";
import { useState } from "react";
import { Canvas, type CanvasView } from "./Canvas";
import { operationMode, operationPurpose } from "./catalog";
import { fieldsOf, record, title, type Data, type Tool } from "./scene";

function parsed(raw: string, schema: Data): unknown {
  if (schema.type === "string" || (!schema.type && !raw.trim().match(/^[\[{]/)))
    return raw;
  if (schema.type === "integer" || schema.type === "number") {
    const n = Number(raw);
    if (
      !raw.trim() ||
      !Number.isFinite(n) ||
      (schema.type === "integer" && !Number.isInteger(n))
    )
      throw new InputHint("Enter a valid " + schema.type + ".");
    return n;
  }
  if (schema.type === "boolean") {
    if (raw === "true") return true;
    if (raw === "false") return false;
    throw new InputHint("Choose true or false.");
  }
  const value: unknown = JSON.parse(raw);
  if (
    (schema.type === "array" && !Array.isArray(value)) ||
    (schema.type === "object" && !record(value))
  )
    throw new InputHint("Enter a JSON " + schema.type + ".");
  return value;
}
export function Operation({
  tool,
  view,
  submit,
}: {
  tool: Tool;
  view: CanvasView;
  submit: (args: Data) => Promise<void>;
}) {
  const props = record(tool.input.properties) ? tool.input.properties : {},
    keys = fieldsOf(props),
    required = Array.isArray(tool.input.required) ? tool.input.required : [];
  const [values, set] = useState<Record<string, string>>({}),
    [editing, edit] = useState<string | null>(null),
    [busy, lock] = useState(false),
    [error, report] = useState<MeliMessage>("");
  const free = !keys.length && tool.input.additionalProperties !== false;
  const shown = free ? ["request"] : keys;
  async function send() {
    if (busy) return;
    try {
      const args: Data = {};
      for (const k of keys) {
        const raw = values[k],
          field = props[k];
        if (!raw?.trim()) {
          if (required.includes(k))
            throw new InputHint(title(k) + " is required.");
          continue;
        }
        args[k] = parsed(raw, record(field) ? field : {});
      }
      const raw = free && values.request ? JSON.parse(values.request) : args;
      if (!record(raw)) throw new InputHint("Arguments must be a JSON object.");
      lock(true);
      report("");
      await submit(raw);
    } catch (e) {
      report(
        e instanceof SyntaxError
          ? "Enter valid JSON and try again."
          : problem(e, "Meli couldn’t complete this operation."),
      );
    } finally {
      lock(false);
    }
  }
  const f = editing ? props[editing] : null,
    schema = record(f) ? f : {};
  return (
    <>
      <Canvas
        view={{
          ...view,
          heading: title(tool.name),
          subtitle: operationPurpose(tool),
          entries: shown.map((k) => ({
            title: title(k) + (required.includes(k) ? " · required" : ""),
            detail: values[k] || "Set value",
            action: () => edit(k),
          })),
          actions: [
            {
              label: operationMode(tool),
              disabled: busy,
              invoke: () => void send(),
            },
          ],
          message: error || view.message,
        }}
      />
      {editing && (
        <dialog
          open
          aria-label={"Edit " + title(editing)}
          className="native-dialog"
        >
          <form
            onSubmit={(e) => {
              e.preventDefault();
              edit(null);
            }}
          >
            <label>
              {title(editing)}
              {typeof schema.description === "string" && (
                <small>{schema.description}</small>
              )}
              {Array.isArray(schema.enum) || schema.type === "boolean" ? (
                <select
                  autoFocus
                  value={values[editing] ?? ""}
                  onChange={(e) =>
                    set({ ...values, [editing]: e.target.value })
                  }
                >
                  <option value="">Choose…</option>
                  {(Array.isArray(schema.enum)
                    ? schema.enum
                    : [true, false]
                  ).map((x) => (
                    <option key={String(x)}>{String(x)}</option>
                  ))}
                </select>
              ) : (
                <textarea
                  autoFocus
                  value={values[editing] ?? ""}
                  onChange={(e) =>
                    set({ ...values, [editing]: e.target.value })
                  }
                />
              )}
            </label>
            <button>Done</button>
          </form>
        </dialog>
      )}
    </>
  );
}
