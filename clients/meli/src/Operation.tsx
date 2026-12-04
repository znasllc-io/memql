import { InputHint, problem, temporaryFailure, type MeliMessage } from "./problems";
import { useEffect, useLayoutEffect, useMemo, useReducer, useRef, useState } from "react";
import { Canvas, type CanvasView } from "./Canvas";
import { operationLabel, operationMode, operationPurpose } from "./catalog";
import { Result } from "./Result";
import { GeneratedUtility } from "./GeneratedUtility";
import type { CanvasPosition, Place } from "./navigation";
import type { Request } from "./data";
import { fieldsOf, record, title, type Data, type Tool } from "./scene";

function privateSchema(schema: unknown): boolean {
  if (!record(schema)) return false;
  if (schema.writeOnly === true || schema.format === "password") return true;
  if (record(schema.properties)) {
    const visible = fieldsOf(schema.properties);
    if (Object.entries(schema.properties).some(([key, field]) => !visible.includes(key) || privateSchema(field)))
      return true;
  }
  return privateSchema(schema.items) || [schema.anyOf, schema.oneOf, schema.allOf]
    .some(branches => Array.isArray(branches) && branches.some(privateSchema));
}

function validateValue(value: unknown, schema: Data, label: string) {
  const type = schema.type;
  const valid = type === "array" ? Array.isArray(value)
    : type === "object" ? record(value)
    : type === "integer" ? Number.isInteger(value)
    : type === "number" ? typeof value === "number" && Number.isFinite(value)
    : type === "boolean" || type === "string" ? typeof value === type : true;
  if (!valid) throw new InputHint("Enter a valid " + type + " for " + label + ".");
  if (Array.isArray(schema.enum) && !schema.enum.some(item => JSON.stringify(item) === JSON.stringify(value)))
    throw new InputHint("Choose an available value for " + label + ".");
  if (Array.isArray(value) && record(schema.items))
    for (const item of value) validateValue(item, schema.items, label);
  if (record(value)) {
    if (Array.isArray(schema.required) && schema.required.some(key => typeof key === "string" &&
        (!Object.hasOwn(value, key) || value[key] == null ||
          (typeof value[key] === "string" && !value[key].trim()))))
      throw new InputHint("Fill in the required fields for " + label + ".");
    if (record(schema.properties)) {
      for (const [key, field] of Object.entries(schema.properties))
        if (Object.hasOwn(value, key) && record(field)) validateValue(value[key], field, title(key));
    }
  }
}

function fieldValue(raw: string, schema: Data, label: string, required: boolean): unknown {
  if (!raw.trim()) {
    if (required) throw new InputHint(label + " is required.");
    return undefined;
  }
  const type = schema.type;
  let value: unknown = raw;
  const structured = type === "object" || type === "array" || (!type && /^[\[{]/.test(raw.trim()));
  if (structured || type === "boolean" || type === "integer" || type === "number") {
    try { value = JSON.parse(raw); }
    catch {
      throw new InputHint(structured ? "Enter valid JSON for " + label + "." : "Enter a valid " + type + " for " + label + ".");
    }
  } else if (!type && Array.isArray(schema.enum)) {
    value = schema.enum.find(item => String(item) === raw);
  }
  validateValue(value, schema, label);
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
  const key = JSON.stringify([authorityKey, tool.app, tool.kind, tool.name, tool.directAction, tool.input, tool.output]);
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
  const props = record(tool.input.properties) ? tool.input.properties : {};
  const keys = fieldsOf(props).filter(key => !privateSchema(props[key]));
  const required = Array.isArray(tool.input.required)
    ? tool.input.required.filter((key): key is string => typeof key === "string") : [];
  const free = !Object.keys(props).length && tool.input.additionalProperties !== false;
  const shown = free ? ["request"] : keys;
  const values = memory.values;
  const unavailable = required.some(key => !keys.includes(key)) && !free;
  const missingRequired = free ? required.length > 0 && !values.request?.trim()
    : required.some(key => !values[key]?.trim());
  function fieldLabel(key: string) {
    const field = props[key];
    if (record(field) && typeof field.title === "string" && field.title.trim())
      return field.title.trim();
    return title(key).replace(/\bid\b/gi, "ID");
  }
  function fieldSchema(key: string): Data {
    if (free) return { ...tool.input, type: "object" };
    const field = props[key];
    return record(field) ? field : {};
  }
  const [editing, edit] = useState<{ key: string; id: number }>();
  const commandId = useRef(0);
  const editorOpen = useRef(false);
  const [busy, lock] = useState(false);
  const [error, report] = useState<MeliMessage>("");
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
  function beginField(key: string) {
    if (submitting.current || active.current !== memory) return;
    report("");
    editorOpen.current = true;
    edit({ key, id: ++commandId.current });
  }
  function closeField() {
    if (editing?.id !== commandId.current) return;
    commandId.current++;
    editorOpen.current = false;
    edit(undefined);
    report("");
  }
  function stageField(raw: string) {
    if (!editing || editing.id !== commandId.current || active.current !== memory) return;
    const { key } = editing;
    try {
      const value = fieldValue(raw, fieldSchema(key), fieldLabel(key), free ? required.length > 0 : required.includes(key));
      memory.values = { ...memory.values, [key]: value === undefined ? "" : raw };
      closeField();
    } catch (error) {
      report(problem(error, "Meli couldn’t set this value."));
    }
  }
  async function send() {
    if (editorOpen.current || unavailable || submitting.current || active.current !== memory) return;
    try {
      const args: Data = {};
      for (const key of keys) {
        const value = fieldValue(memory.values[key] ?? "", fieldSchema(key), fieldLabel(key), required.includes(key));
        if (value !== undefined) args[key] = value;
      }
      const raw = free ? fieldValue(memory.values.request ?? "", fieldSchema("request"), "Request", required.length > 0) ?? {} : args;
      if (!record(raw)) throw new InputHint("Arguments must be a JSON object.");
      submitting.current = true;
      lock(true);
      report("");
      await submit(raw);
    } catch (e) {
      report(problem(e, "Meli couldn’t complete this operation."));
    } finally {
      submitting.current = false;
      lock(false);
    }
  }
  const schema = editing ? fieldSchema(editing.key) : {};
  const options = Array.isArray(schema.enum) ? schema.enum.map(String)
    : schema.type === "boolean" ? ["true", "false"] : undefined;
  const formReady = !editing && !unavailable && !missingRequired;
  const command: CanvasView["command"] = editing ? {
    purpose: "field", label: "Set value", context: fieldLabel(editing.key), id: editing.id,
    initialValue: values[editing.key] ?? "", required: free ? required.length > 0 : required.includes(editing.key),
    options,
    inputType: schema.type === "array" || schema.type === "object" || schema.format === "multiline" ? "multiline" : undefined,
    busy, submit: stageField, cancel: closeField,
  } : view.command;
  return (
    <GeneratedUtility
      scope={"form/" + tool.app + "/" + tool.name}
      request={memory.request}
      schema={formFields}
      items={shown.map((key) => {
        const field = props[key];
        return {
          id: key,
          data: {
            name: fieldLabel(key),
            description: record(field) && typeof field.description === "string" ? field.description : "",
          },
          field: { value: values[key], required: free ? required.length > 0 : required.includes(key) },
          open: () => beginField(key),
        };
      })}
      pagination={{
        noun: "Fields", viewLabel: operationLabel(tool), start: page, selectStart: selectPage,
        sourceKey: tool.name,
        trail: { active: 0, authorityKey: memory.key, groups: [{
          id: "fields", label: operationLabel(tool), start: page, open: (offset) => selectPage(offset ?? page),
        }] },
      }}
      controls={{ save: tool.directAction && !formReady ? undefined : {
        label: tool.directAction ?? operationMode(tool),
        disabled: busy || !formReady,
        invoke: () => void send(),
      } }}
      view={{ ...view, command, heading: operationLabel(tool), subtitle: operationPurpose(tool),
        message: error || (unavailable ? "This operation requires input unavailable in this form." : view.message) }}
    />
  );
}
