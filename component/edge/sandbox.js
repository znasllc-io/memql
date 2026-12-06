// Loaded by the edge only after the sandbox's site-scoped review grant is accepted.
(() => {
  if (window !== window.top || document.querySelector("memql-review-tools"))
    return;
  const version = document.currentScript?.dataset.memqlVersion;
  const host = document.createElement("memql-review-tools");
  host.setAttribute("popover", "manual");
  const root = host.attachShadow({ mode: "open" });
  const style = document.createElement("style");
  style.textContent = `
    :host { all:initial; position:fixed; inset:auto max(12px,env(safe-area-inset-right)) max(12px,env(safe-area-inset-bottom)) auto;
      z-index:2147483647; padding:0; margin:0; border:0; background:transparent; color-scheme:light dark; overflow:visible;
      font:14px/1.45 system-ui,sans-serif; color:light-dark(#16202a,#f6f8fb) }
    * {box-sizing:border-box} [hidden] {display:none!important}
    section,button.launch {background:light-dark(rgba(246,249,251,.95),rgba(31,38,46,.96));
      border:1px solid light-dark(#adb9c3,#687480); box-shadow:0 4px 18px #0003; backdrop-filter:blur(18px)}
    section {width:min(300px,calc(100vw - 24px)); max-height:calc(100dvh - 76px); overflow:auto; padding:16px; border-radius:12px; margin-bottom:8px}
    h2 {font-size:16px;margin:0 0 10px} form,label {display:grid;gap:5px} form{gap:10px}
    button,input,select,textarea {font:inherit;color:inherit} input,select,textarea {width:100%;padding:7px}
    button {cursor:pointer;border:1px solid light-dark(#acb7c1,#6f7a86);background:transparent;border-radius:5px;padding:6px 10px}
    button:disabled {opacity:.55;cursor:default} :focus-visible {outline:2px solid light-dark(#1763b0,#82c2ff);outline-offset:2px}
    .launch {width:44px;height:44px;float:right;padding:0;border-radius:50%;font-size:21px} p:empty {display:none} p {margin:8px 0}
    @media (prefers-reduced-transparency:reduce) {section,button.launch {background:Canvas;backdrop-filter:none}}
  `;
  function element(tag, text) {
    const node = document.createElement(tag);
    if (text) node.textContent = text;
    return node;
  }
  function button(label, click) {
    const b = element("button", label);
    b.type = "button";
    b.addEventListener("click", click);
    return b;
  }
  const panel = element("section");
  panel.id = "review-tools";
  panel.hidden = true;
  const launch = button("◇", () => show(panel.hidden));
  launch.className = "launch";
  launch.setAttribute("aria-label", "Sandbox tools");
  launch.title = "Sandbox tools";
  launch.setAttribute("aria-controls", panel.id);
  launch.setAttribute("aria-expanded", "false");
  root.append(style, panel, launch);
  function mount() {
    // A modal makes its siblings inert. Place the control in the active dialog
    // while it is open so keyboard and pointer input still reach both surfaces.
    const parent =
      [...document.querySelectorAll("dialog:modal")].at(-1) || document.body;
    if (host.parentNode !== parent) parent.append(host);
    if (host.showPopover && !host.matches(":popover-open")) host.showPopover();
  }
  mount();
  new MutationObserver(mount).observe(document.body, {
    subtree: true,
    childList: true,
    attributes: true,
    attributeFilter: ["open"],
  });
  function show(open) {
    panel.hidden = !open;
    launch.setAttribute("aria-expanded", String(open));
    if (!open) {
      stopPicking();
      launch.focus();
    }
  }
  root.addEventListener("keydown", (event) => {
    if (event.key === "Escape" && !panel.hidden) {
      event.preventDefault();
      event.stopPropagation();
      show(false);
    }
  });
  let familyApproval;
  let pending,
    picking = false,
    target = "",
    draft = "",
    path = "",
    noteId = "";
  const results = {
    checkout: [
      ["paid", "Payment succeeds"],
      ["declined", "Declined"],
      ["requires_action", "Extra authentication required"],
      ["pending", "Payment processing"],
    ],
    verification: [
      ["approved", "18+ approved"],
      ["underage", "Under 18 (blocks hosting and adding credit)"],
      ["declined", "Declined"],
      ["in_review", "Manual review"],
      ["expired", "Session expired"],
    ],
  };
  function stopPicking() {
    document.removeEventListener("click", selectElement, true);
    document.removeEventListener("keydown", cancelPick, true);
    picking = false;
  }
  function cancelPick(event) {
    if (event.key === "Escape") {
      event.preventDefault();
      event.stopPropagation();
      stopPicking();
      show(true);
    }
  }
  function selectElement(event) {
    if (
      event.composedPath().includes(host) ||
      !(event.target instanceof Element)
    )
      return;
    event.preventDefault();
    event.stopImmediatePropagation();
    stopPicking();
    const pieces = [];
    for (
      let node = event.target;
      node && node !== document.body && pieces.length < 8;
      node = node.parentElement
    ) {
      const siblings = [...(node.parentElement?.children || [])].filter(
        (s) => s.localName === node.localName,
      );
      pieces.unshift(
        node.localName +
          (siblings.length > 1
            ? ":nth-of-type(" + (siblings.indexOf(node) + 1) + ")"
            : ""),
      );
    }
    target = pieces.join(" > ");
    path = location.pathname;
    renderNotes();
    show(true);
  }
  function field(text, control) {
    const label = element("label", text);
    label.append(control);
    return label;
  }
  function message() {
    const p = element("p");
    p.setAttribute("role", "status");
    return p;
  }
  function heading(text) {
    panel.replaceChildren(element("h2", text));
    panel.setAttribute("role", "region");
    panel.setAttribute("aria-label", text);
  }
  function backButton() {
    return button("Back", () => {
      stopPicking();
      home();
      panel.querySelector("button")?.focus();
    });
  }
  function renderNotes() {
    heading("Review note");
    const form = element("form"),
      note = element("textarea"),
      status = message();
    note.rows = 3;
    note.maxLength = 2000;
    note.required = true;
    note.value = draft;
    note.addEventListener("input", () => {
      draft = note.value;
    });
    const pick = button(
      target ? "Choose another element" : "Select an element",
      () => {
        if (picking) return;
        picking = true;
        document.addEventListener("click", selectElement, true);
        document.addEventListener("keydown", cancelPick, true);
        status.textContent = "Select an element on the page, or press Escape.";
      },
    );
    const save = element("button", "Send note");
    save.type = "submit";
    form.append(pick, element("p", target), field("Note", note), save, status);
    form.addEventListener("submit", async (event) => {
      event.preventDefault();
      if (save.disabled || !note.value.trim()) return;
      save.disabled = true;
      noteId ||= crypto.randomUUID();
      try {
        await json("/_memql/sandbox/notes", {
          id: noteId,
          version,
          path: path || location.pathname,
          element: target,
          body: note.value.trim(),
        });
        draft = "";
        target = "";
        path = "";
        noteId = "";
        home("Note sent to the site owner.");
      } catch (error) {
        status.textContent = error.message;
      } finally {
        save.disabled = false;
      }
    });
    panel.append(form, backButton());
    note.focus();
  }
  async function json(url, body) {
    const response = await fetch(url, {
      method: body ? "POST" : "GET",
      credentials: "same-origin",
      cache: "no-store",
      signal: AbortSignal.timeout(15000),
      ...(body
        ? {
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(body),
          }
        : {}),
    });
    if (response.status === 204) return;
    const data = await response.json().catch(() => ({}));
    if (!response.ok) {
      const messages = {
        tester_code_incorrect: "Incorrect tester code.",
        tester_code_required: "Enter your tester code.",
        tester_code_paused: "Too many attempts. Try again later.",
        tester_code_expired: "This tester code expired.",
        simulation_disabled: "This simulation is unavailable.",
        operation_finished: "This operation already finished.",
      };
      if (url === "/_memql/sandbox/notes" && response.status === 409) {
        throw Error(
          "The sandbox has a new version. Copy your note and reload before sending.",
        );
      }
      const reason = data.reason || data.error;
      if (
        reason === "tester_code_incorrect" &&
        Number.isInteger(data.attemptsLeft) &&
        data.attemptsLeft > 0
      ) {
        throw Error(
          "Incorrect tester code. Attempts remaining: " +
            data.attemptsLeft +
            ".",
        );
      }
      throw Error(
        messages[reason] ||
          "The request could not be completed. Check your access and try again.",
      );
    }
    return data;
  }
  function home(text = "") {
    heading("Sandbox");
    panel.append(button("Review note", renderNotes));
    if (familyApproval) panel.append(button("Review guardian approval", renderFamily));
    if (pending)
      panel.append(
        button(
          pending.kind === "checkout" ? "Review payment" : "Review age check",
          renderProvider,
        ),
      );
    if (text) {
      const status = message();
      status.textContent = text;
      panel.append(status);
    }
  }
  function renderProvider() {
    const op = pending;
    if (!op) return home();
    heading(
      op.kind === "checkout"
        ? "Payment simulation"
        : "Age verification simulation",
    );
    const form = element("form"),
      select = element("select"),
      code = element("input"),
      status = message();
    for (const [value, label] of results[op.kind]) {
      const option = element("option", label);
      option.value = value;
      select.append(option);
    }
    code.type = "password";
    code.autocomplete = "off";
    code.maxLength = 64;
    code.required = true;
    const send = element("button", "Apply result");
    send.type = "submit";
    send.disabled = true;
    code.addEventListener("input", () => {
      send.disabled = op.busy || !code.value.trim();
    });
    const cancel = button(
      op.kind === "checkout" ? "Cancel checkout" : "Leave age check",
      () => apply(true),
    );
    async function apply(backOut) {
      if (op.busy || pending !== op) return;
      op.busy = true;
      send.disabled = true;
      cancel.disabled = true;
      try {
        const url = "/_memql/calls/account",
          state = await json(url);
        if (
          pending !== op ||
          !state.authenticated ||
          state.account?.accountId !== op.accountId ||
          state.lifecycle?.mode !== "mock" ||
          state.lifecycle[op.kind]?.id !== op.operationId
        )
          throw Error(
            "The active account or operation changed. Reopen the provider step.",
          );
        await json(url, {
          action: "mock_" + op.kind + "_complete",
          accountId: op.accountId,
          operationId: op.operationId,
          outcome: backOut
            ? op.kind === "checkout"
              ? "cancelled"
              : "abandoned"
            : select.value,
          ...(backOut ? {} : { testerCode: code.value }),
        });
        code.value = "";
        if (pending === op) {
          pending = undefined;
          home("Result applied.");
          show(false);
        }
        op.onComplete?.();
      } catch (error) {
        status.textContent = error.message;
      } finally {
        op.busy = false;
        send.disabled = !code.value.trim();
        cancel.disabled = false;
      }
    }
    form.addEventListener("submit", (event) => {
      event.preventDefault();
      void apply(false);
    });
    form.append(
      field("Outcome", select),
      field("Tester access code", code),
      send,
      cancel,
      status,
    );
    panel.append(form, backButton());
  }
  function renderFamily() {
    heading("Guardian approval simulation");
    panel.append(element("p", "This practice approval applies only in this sandbox. It does not establish parental consent."));
    function finish(approved) {
      const callback = familyApproval;
      familyApproval = undefined;
      home();
      show(false);
      callback?.(approved);
    }
    panel.append(button("Continue practice approval", () => finish(true)), button("Cancel", () => finish(false)));
  }
  window.addEventListener("memql:review-family-approval", event => {
    if (pending || familyApproval || typeof event.detail?.finish !== "function") return;
    event.preventDefault();
    familyApproval = event.detail.finish;
    stopPicking();
    renderFamily();
    show(true);
    panel.querySelector("button")?.focus();
  });
  window.addEventListener("memql:provider-open", (event) => {
    const d = event.detail;
    if (
      !d ||
      !Object.hasOwn(results, d.kind) ||
      typeof d.operationId !== "string" ||
      !d.operationId ||
      typeof d.accountId !== "string" ||
      !d.accountId
    )
      return;
    if (pending?.busy || familyApproval) return;
    event.preventDefault();
    stopPicking();
    pending = {
      kind: d.kind,
      operationId: d.operationId,
      accountId: d.accountId,
      onComplete: d.onComplete,
    };
    renderProvider();
    show(true);
    root.querySelector("select")?.focus();
  });
  home();
})();
