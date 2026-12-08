# Account switching visual acceptance

Fixture: `/accounts-switching.html` over `qa/vite.config.ts`. It uses the real
Shell and builtin-call boundary with local fixture answers; no credential,
cluster row, installation write or real reload is involved. A confirmed fixture
switch records the reload in the document title.

## Rendered review

Reviewed the production components in the embedded browser, including DOM-level
and trusted pointer input, real keyboard Enter, native dialog focus/dismissal,
and device emulation at 390 × 844.

- Chooser, light and dark: Primary is preselected and marked Default; Acme is a
  separate actual row target; Continue confirms the selected account. The shared
  responsive RecordList wrapping remains intact.
- Enter on Continue and Enter on an account row each choose exactly once; row
  Enter names that row's account, not a previously selected one.
- Profile → Accounts, light: the dock name opens Accounts directly, Current is
  visible, role and Primary account stay quiet, and Sign out remains available.
- Open-window switch confirmation, dark and reduced motion: Files stays beside
  Profile, the question and Switch/Cancel remain in place, and a real Switch
  click reaches the reload handoff.
- Phone home, light and dark/reduced motion: Primary is the home title; opening
  Files changes the title to Files. DOM measurements put the phone root at
  exactly 390 × 844. The guest screenshot contains an unrelated blank region to
  the right; the inspected content region is the complete 390px phone root.
- Front-door outsider: one refusal sentence and a working Sign out, with no
  chooser or desktop.
- Profile denied: the shell-owned Accounts dialog opens, and a real Acme click
  switches without needing Profile.
- Read failure/retry: the first failure says no switch occurred; a real Try
  again click reaches the populated chooser.
- Pending: the shared entry loader says Finding your accounts, with no desktop.
- One account: no chooser, dock account name or Profile Accounts section.
- Refusal: the choice stays at the list with the refusal sentence. The source
  suite separately proves the list re-read and the other-tab/stream reloads.

Task-local screenshot evidence is under `verification/push2/screenshots/` in the
working task directory. It is review evidence, not a browser fixture dependency.

## Regression found and fixed

The first browser run exposed a stale mount-time registry in the long-lived
shell actions object: the dock could see Accounts after the async list landed,
but `openApp` still evaluated the initial registry. `chrome/state.tsx` now reads
the current registry through a ref for app opening, pinning and widgets. The
`dock.test.tsx` case in which accounts arrive after mount covers it; the browser
then opened Profile → Accounts directly, without a duplicate dialog.

Source verification after the final fixes: 8,334 OS tests in 577 files passed
in the CI lane, 500 TypeScript SDK tests passed, both OS typechecks and the
production OS build passed. The full Go test run, source gates, tagged builds,
module integrity and remaining CI lanes also passed. The fresh-database matrix
is recorded separately with its own logs.
