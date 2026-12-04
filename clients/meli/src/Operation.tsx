import { InputHint, problem, temporaryFailure, type MeliMessage } from "./problems";
import { useEffect, useLayoutEffect, useMemo, useReducer, useRef, useState } from "react";
import { Canvas, type CanvasView } from "./Canvas";
import { operationLabel, operationMode, operationPurpose } from "./catalog";
import { Result } from "./Result";
import { GeneratedUtility } from "./GeneratedUtility";
import type { CanvasPosition, Place } from "./navigation";
import type { Request } from "./data";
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
interface OperationProps {
  tool: Tool;
  view: CanvasView;
  submit: (args: Data) => Promise<void>;
  request: Request;
  open: (next: Place) => void;
  authorityKey: string;
}
type OperationState = NonNullable<CanvasPosition["operation"]>;

export function Operation(props: OperationProps) {
  const { view: { position }, tool, request, authorityKey } = props;
  const key = JSON.stringify([authorityKey, tool.app, tool.kind, tool.name, tool.input, tool.output]);
  const memory = useMemo<OperationState>(() => {
    const prior = position?.operation;
    if (prior?.request === request && prior.key === key) return prior;
    const next = { key, request, values: {} };
    if (position) {
      position.operation = next;
      position.resultOffset = 0;
      position.visuals = undefined;
    }
    return next;
  }, [position, request, key]);
  const schema = tool.input;
  // FunctionInputJSONSchema emits {type: "object"} for a MemQL function with no args block.
  const noFields = schema.properties === undefined
    ? schema.type === "object" || schema.additionalProperties === false
    : record(schema.properties) && !Object.keys(schema.properties).length;
  const readOnOpen = tool.kind === "query" && noFields &&
    !(Array.isArray(schema.required) && schema.required.length) &&
    (schema.additionalProperties === undefined || schema.additionalProperties === false);
  return readOnOpen
    ? <ReadOperation key={key} {...props} memory={memory} />
    : <OperationForm key={key} {...props} memory={memory} />;
}

// This group owns its read. Turning away aborts a pending request and returning
// to a completed group restores the same authorized response and result offset.
function ReadOperation({
  tool, view, open, memory,
}: OperationProps & { memory: OperationState }) {
  const [attempt, retry] = useReducer((n: number) => n + 1, 0);
  const [, repaint] = useReducer((n: number) => n + 1, 0);
  const [failure, fail] = useState<{ message: MeliMessage; retryable: boolean }>();
  const label = operationLabel(tool);
  useEffect(() => {
    if (memory.result) return;
    const abort = new AbortController();
    async function load() {
      try {
        const data = await memory.request(
          "/utcp/tools/" + encodeURIComponent(tool.name), "POST", {}, abort.signal,
        );
        if (abort.signal.aborted) return;
        memory.result = { type: "result", app: tool.app, tool: tool.name,
          label, path: "root", schema: tool.output, data };
        repaint();
      } catch (error) {
        if (!abort.signal.aborted)
          fail({ message: problem(error, "Meli couldn’t read these records."),
            retryable: temporaryFailure(error) });
      }
    }
    void load();
    return () => abort.abort();
    // The memory changes when the verified client, authority or tool schema
    // changes. Periodic manual refreshes with the same contract retain it.
  }, [memory, attempt]);
  if (memory.result)
    return <Result place={memory.result} catalogLabel={tool.label} request={memory.request} view={view} open={open} />;
  return <Canvas view={{
    ...view, heading: label, subtitle: operationPurpose(tool),
    message: failure?.message ?? view.message,
    deck: {
      noun: label, choices: { layout: "stack", items: [] }, sourceKey: tool.name,
      start: 0, selectStart: () => {},
      sections: [{ noun: label, text: failure ? "Records unavailable." : "Loading records…" }],
      controls: failure?.retryable ? [{ label: "Try again", invoke: () => { fail(undefined); retry(); } }] : [],
    },
  }} />;
}

const formFields = {
  type: "array",
  items: { type: "object", properties: { name: { type: "string" }, description: { type: "string" } } },
};

function OperationForm({
  tool, view, submit, memory,
}: OperationProps & { memory: OperationState }) {
  const props = record(tool.input.properties) ? tool.input.properties : {},
    keys = fieldsOf(props),
    required = Array.isArray(tool.input.required) ? tool.input.required : [];
  function fieldLabel(key: string) {
    const field = props[key];
    if (record(field) && typeof field.title === "string" && field.title.trim())
      return field.title.trim();
    return title(key).replace(/\bid\b/gi, "ID");
  }
  const values = memory.values;
  const missingRequired = keys.some((key) => required.includes(key) && !values[key]?.trim());
  const [, redraw] = useReducer((n: number) => n + 1, 0);
  const [editing, edit] = useState<string | null>(null),
    [busy, lock] = useState(false),
    [error, report] = useState<MeliMessage>("");
  const submitting = useRef(false);
  const active = useRef<OperationState | null>(null);
  useLayoutEffect(() => {
    active.current = memory;
    return () => { active.current = null; };
  }, [memory]);
  const [page, setPage] = useState(view.position?.resultOffset ?? 0);
  function selectPage(offset: number) {
    if (view.position) view.position.resultOffset = offset;
    setPage(offset);
  }
  function update(field: string, value: string) {
    memory.values = { ...memory.values, [field]: value };
    report("");
    redraw();
  }
  const free = !keys.length && tool.input.additionalProperties !== false;
  const shown = free ? ["request"] : keys;
  async function send() {
    if (submitting.current || active.current !== memory) return;
    try {
      const args: Data = {};
      const values = memory.values;
      for (const k of keys) {
        const raw = values[k],
          field = props[k];
        if (!raw?.trim()) {
          if (required.includes(k))
            throw new InputHint(fieldLabel(k) + " is required.");
          continue;
        }
        args[k] = parsed(raw, record(field) ? field : {});
      }
      const raw = free && values.request ? JSON.parse(values.request) : args;
      if (!record(raw)) throw new InputHint("Arguments must be a JSON object.");
      submitting.current = true;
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
      submitting.current = false;
      lock(false);
    }
  }
  const f = editing ? props[editing] : null,
    schema = record(f) ? f : {};
  return (
    <>
      <GeneratedUtility
        scope={"form/" + tool.app + "/" + tool.name}
        request={memory.request}
        schema={formFields}
        items={shown.map((key) => {
          const field = props[key];
          return {
            id: key,
            data: {
              name: fieldLabel(key) + (required.includes(key) ? " · required" : ""),
              description: record(field) && typeof field.description === "string" ? field.description : "",
            },
            inputValue: values[key] || "Set value",
            open: () => edit(key),
          };
        })}
        pagination={{
          noun: "Fields", viewLabel: operationLabel(tool), start: page, selectStart: selectPage,
          sourceKey: tool.name,
          trail: { active: 0, authorityKey: memory.key, groups: [{
            id: "fields", label: operationLabel(tool), start: page, open: (offset) => selectPage(offset ?? page),
          }] },
        }}
        controls={{ save: { label: operationMode(tool), disabled: busy || missingRequired, invoke: () => void send() } }}
        view={{ ...view, heading: operationLabel(tool), subtitle: operationPurpose(tool), message: error || view.message }}
      />
      {editing && (
        <dialog
          open
          aria-label={"Edit " + fieldLabel(editing)}
          className="native-dialog"
        >
          <form
            onSubmit={(e) => {
              e.preventDefault();
              edit(null);
            }}
          >
            <label>
              {fieldLabel(editing)}{required.includes(editing) ? " · required" : ""}
              {typeof schema.description === "string" && (
                <small>{schema.description}</small>
              )}
              {Array.isArray(schema.enum) || schema.type === "boolean" ? (
                <select
                  autoFocus
                  aria-required={required.includes(editing)}
                  value={values[editing] ?? ""}
                  onChange={(e) =>
                    update(editing, e.target.value)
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
                  aria-required={required.includes(editing)}
                  value={values[editing] ?? ""}
                  onChange={(e) =>
                    update(editing, e.target.value)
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
