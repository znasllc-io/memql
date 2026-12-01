# The MemQL OS interface language

[Supervised Visual Composition](SUPERVISED-VISUAL-COMPOSITION.md) extends this
language for tangible configuration and supervised assistance. This document
owns the shared layout, controls, copy and interaction rules; composition uses
those rules to expose objects and relationships. Fleet is its first approved
implementation; broader app refactors require separate approval. Start UI/UX
work with the repository's [memql-ui-design skill](../../.agents/skills/memql-ui-design/SKILL.md).

Twelve rules. Ten are owner-set (epic memql#4848); 11 and 12 came out of
epic memql#4937, and 11 is mostly a RATIFICATION -- Bin, Campaigns, Users,
Accounts and Training already complied, and Deployables was the violation. They exist because the apps drifted
into four section languages while every control came from one kit -- the
drift was in the LAYOUT GRAMMAR, not the vocabulary. Each rule names the kit
piece that encodes it; when a rule and a surface disagree, the surface is
wrong.

Themes sit ON TOP of these rules, never under them: a pack carries colour
and wallpaper values only (see `src/themes/`), so nothing here is themeable.

1. **Every section opens with the Head.** Title, at most one primary
   action, nothing else standing. No section renders a control strip before
   its content. Encoded by `kit` `Head` (its `meta` slot carries a quiet
   count or scope note). Counts come from the authorized filtered collection
   only after its read settles; unavailable is not zero.
   Routine refresh buttons are absent. Use graph subscriptions where supported;
   otherwise use the shared `AutoRefresh` recovery cadence for read-only data.
   Pause hidden/offline views, avoid overlapping requests, and cancel stale reads.
   Explicit probes and writes stay deliberate actions; never repeat them on a timer.
   Creation actions use the shared icon-only `AddButton` (plus), with an
   accessible label and tooltip. Keep it borderless in light and dark, with
   theme-aware icon color, hover feedback and a visible keyboard focus ring.
   Use the shared component’s style for creation links too; never add per-app
   borders. The one exception is the Files Head, where José asked for Add to
   be easier to see (Nov 19 2026): `AddButton outlined` draws the plus and a
   thin outline in the accent, still with no word (Jesús's pick, Nov 20).
   Do not replace it with a text button such as
   "Connect GitHub account". A settings page is titled **Settings**; subjects
   such as **GitHub accounts** are sections beneath that title, with their Add
   control on the section heading (`kit` `Subhead` `actions`). Settings lists
   use the available width.
   **Every record list is flat and has no horizontal row dividers.** Use the
   shared `RecordList` / `RecordRow` (or `LiveList` for live collections): rows
   stand apart through spacing, aligned text and their whole-row hover wash.
   This is the default across OS apps, including rows with separate actions
   and live wrappers; never add per-app row borders. Keep names prominent,
   descriptions and supporting facts quiet, and state legible in words with
   a small tone mark. Row metadata is plain text, without tag, badge or chip
   boxes; retain every fact, icon, tooltip and action. The shared row styles
   give existing `Chip` content that plain-text treatment inside records.
   Editable choices and removable filters remain controls outside the row.
   `data-os-dividers="none"` still removes detail-section dividers on surfaces
   using that layout; record lists do not need an opt-in.

   Selection controls use straight edges (`--os-selection-radius`), including
   local tabs, choice cards, menu options and equipment choices. Show selection
   with the theme accent, fill or underline; avoid rounded selection outlines.
   Notices, warnings, errors and status panels also use straight edges. Keep
   their tone marks straight, with theme colors and readable text; no curved
   brackets or rounded message outlines. Use the shared `Notice` for feedback.

2. **Filters are questions, not furniture.** Search and facet controls live
   behind one affordance (`kit` `Refine`): collapsed by
   default, expanded while being asked, active constraints as removable
   chips beside it. Place it with sorting beside local tabs when present;
   otherwise use the Head line. A section never shows filter chrome over no content.

3. **Sort is a quiet two-state toggle.** `kit` `SortControl` shows the current
   order and direction icon. A press switches directly to the other order;
   two choices need no menu. Place it at the right of the local tab row
   (`LocalTabs.actions`), keeping the Head’s Add button by itself. Without
   local tabs, use the right of the Head. The default order stays an
   app-settings preference.
   **Files is the exception to rules 2 and 3** (José, Nov 19 2026; Jesús's
   picks, Nov 20): one search button on its Head opens a hidden panel under
   the Head that pushes the tiles down. Its first line is Fleet's search bar
   (`CardCollectionSearch`, without its add) choosing a kind of file; its
   second holds Sort (Name, Newest first, Oldest first, Size, Kind) and Added.
   The kind menu also holds Label, Source and Client, each a group with its own
   single choice under the kinds (Jesús, Nov 20 2026, draft p17 Option C); its
   button reads the kind plus "+N" while N of those are on. Closing the panel
   ends the search and clears all four, and keeps the order.

4. **Micro-preferences live in the app's Settings section.** Show revoked,
   show deactivated, include archived, default sort -- preferences, not
   toolbar chrome. The empty state points at the setting when hiding is why
   it is empty.

5. **One control line.** Inputs, selects, buttons and choices all
   stand `--os-control-h` tall at `--os-text-base`. Field-shaped controls
   share `--os-radius-xs`; choices use the straight `--os-selection-radius`.
   Ask shares the window header
   and icon controls, app-content text scale and page gutters; its sheet
   dimensions do not define a separate scale for its contents. Selects drop UA chrome
   (`Select` draws its own currentColor chevron). A date and time is
   `DateTimeInput`, on the line like `Input`; a single DAY chosen from a month
   (the Files share view's "Pick a date…") is `kit/CalendarMonth`, the OS's own
   calendar with the days that cannot be picked greyed out, never the browser's
   picker; prose is `TextArea`, the one field
   taller than the line (two lines to start, resizable) with the same radius and
   text size. Forms use `Field` --
   label above, control on the line; nothing invents a third field size.

   Dependent selection menus keep unsupported combinations visible and disabled.
   Put short, neutral descriptions in the options themselves, present whether
   enabled or disabled. Changing a selection never opens a warning, inserts an
   inline validation message, shifts the focused interface, or silently changes
   another control. Ask's Route and Where follow this rule: Auto is the default,
   explicit choices remain explicit, and Apps cannot combine with Workbench.
   This is selection guidance, not a new error-reporting surface.

6. **Actions are verbs, nouns are nouns.** An action is never styled as a
   data node it might sit beside -- and the strongest form of that is not to
   seat it among them at all. The Files rail is nouns (places and folders),
   so "New folder" lives on the Head's one Add control beside Upload, where
   "put something here" is asked once; as a muted, hairline-separated row
   between the Library tree and the Desktop place it still read as a folder
   you could open.

   **An act runs once per press, however fast the presses come** (José, Nov
   19: twenty clicks on Save made eighteen copies). A kit `Button`,
   `IconButton`, `ActionBar` act or `Wizard` act whose handler returns the
   act's promise takes no further press until it settles (`kit/oneAtATime`):
   a labelled button says its busy word ("Saving…"), then, given a
   `doneLabel`, its done word with a tick ("Saved ✓") for two seconds, still
   taking no press; an icon-only button just dims. Either way a press holds
   the button for at least half a second, however fast the act finishes (a
   local download takes a few hundredths of a second, so a hold that ended
   with the act let a burst through). Resolve `false` when the act
   did not happen, so the button never says it did. Hand the promise back
   (`onClick={() => save(file)}`, not `void save(file)`); the engine refuses
   the same save while one runs, for agents with no button.
   Download is one of these acts (Head icon, right-click, Shared with me, a
   version's icon, and a double-click on a shared file's or a zip's tile): a burst downloads once, the icon dims for at least half a
   second, and longer while the file is prepared, and the rail says `Downloaded "name".` for five seconds, as it
   says `Saved ...` after Save.

7. **Say it once.** A scope is named in one place. The rail highlights it,
   the Head names it, the list does not re-caption it, placeholders stay
   generic ("Search", not "Search your Library"). Keep every app page minimal:
   show the record, its state and the actions. Tutorials carry general guidance;
   standing descriptions must help with a current decision or actionable problem.
   Do not restate a status badge in prose or add report-age/counting-since
   paragraphs beneath it. Keep necessary loading, error and destructive-action
   confirmation messages concise. Detail pages reuse `Panel`, `Subhead`,
   `Facts` and `Fact`, as the Cluster Mesh node page does, instead of inventing
   another data layout or button arrangement.
   Follow [Details and settings content](#details-and-settings-content) for
   open sections, grouped edits, aligned facts and quiet copying.

8. **One container language.** `Panel` + `Subhead` + `Field` is the
   grouping grammar. Settings groups keep their `fieldset` and `legend`
   SEMANTICS (a legend names its group to assistive tech), but the legend
   dresses as a Subhead and the legend-breaking-the-border box is gone --
   one look, not two. Use spacing within a group; reserve horizontal dividers
   for a change of subject, never between every related field or toggle.
   Add Machine keeps one divider after the operating-system choice, separating
   the machine's identity from its capabilities. Its capability toggles form
   one group with no dividers between them.
   Panel actions align to the right edge in the shared
   `os-panel-actions` row. An action such as Disconnect stays on that same
   edge when it expands into Cancel and confirmation; do not shift the
   controls left or fill the panel width. Confirmation copy sits above them,
   and the confirmation holds presses for a moment after it appears
   (`InPlaceAsk`, rule 12), so the second click of a double-click on the act
   that asked cannot answer it.
   A deliberate MOMENT (the Accounts first-run card's
   eyebrow and headline) may keep its voice; chrome may not.

9. **Real estate belongs to content.** Lists take the window; forms take a
   readable measure; nothing paints half a window of dead space beside a
   half-width column. **A page starts at the same left edge as the list that
   opened it, and runs to the same right edge.** Deployables broke this for
   everything past its list -- a deployable's page in a centred 1080px column,
   its source and history in 760px, its settings in 900px -- so a click on a
   row moved the title 65px sideways at the default window size and 250px in a
   maximised one. The measure belongs to the THING (a sentence at ~80ch, a
   field at ~34rem), never to the page: capping the page to keep a text box
   from stretching is how the margins got painted empty.
   `kit/PageContent` owns the full-width page bounds and responsive horizontal
   gutter for window contents and retained pages. Use it once around the app
   or each retained page, rather than adding width fixes to each section.
   Page roots must not add centered maximum widths; constrain individual prose,
   fields or diagrams inside them when their content needs a readable measure.

10. **In-surface state is never a checkbox.** "Show archived" as a standing
    checkbox is the legacy tell this language exists to remove: archived
    things get a PLACE (the Bin app; the Files rail's Bin) or a settings
    preference (rule 4) -- never chrome that sits in front of content
    forever. Checkboxes belong to forms and settings, where they state a
    choice, not to browsing surfaces, where they would be furniture.

11. **A list and its detail never share a scroll column.** Beside the list
    with its own scroller (`.os-bin-list`), or replacing it with a quiet
    `<- <list name>` in the Head (`ComposePage`, `DeployablePage`) -- both are
    right, and which one depends on how tall the detail is. **Two `Head`s in
    one scroller is the tell that neither happened.** Deployables appended a
    whole page beneath the list it was selected from: 5,069px over 5.9
    viewports, two Heads, thirteen rails. A picture is not an exception --
    the Deploy map points at a deployable and links to its page rather than
    holding one.

12. **Acts follow the state, in one place.** A surface with a lifecycle
    carries one action bar on the window's bottom edge (`kit` `ActionBar`):
    the state in words, then the acts legal from that state, at most three,
    primary last. **An act that is not legal is ABSENT, never disabled** --
    a draft used to render an enabled Archive the server refuses, with no
    control anywhere that could reach the state that guard demands. Nothing
    that changes the thing's state lives anywhere else on the page: Pause at
    y=2412, Archive at 2499 and a cascade that archives a SIBLING at 885 were
    one surface, and the person had to know which was which.
    Account and organization details use this footer too: state on the left,
    Back/Disconnect on the right; Cancel/confirmation stay on that same edge.
    **Everything pressable in a bar is held for a moment after the bar
    changes** (`CONFIRM_SETTLE_MS`, 400 ms): its acts, and whatever it
    draws beside them -- a typed confirmation's Keep it, a question's own
    buttons -- by pointer or by keyboard. A change is any change to what
    the bar offers, whatever caused it and whatever now stands under the
    pointer: an ask turning the bar into a question, the way back from one
    (Discard changes where Keep stood), Pause turning into Resume, a
    refusal drawn beside the acts, an act that only changes its tone, a
    wizard moving to its next step (`scope`). So the second click of a
    double-click cannot answer a question nobody read, or press what the
    first click put there. An ask is the bar's acts (the way out a text
    act, the act itself the button) with the question drawn beside them.
    Every bar, decided in the kit; a bar's first acts, and a bar that did
    not change, take a press at once. Text that changes on its own (the
    measure of a wait, a live figure) goes in the bar's `meta`, in the state
    group outside what the hold watches, never beside the acts, where every
    tick would hold the bar's presses again.
    **A question answered in place, outside any bar, is held the same way**
    (a row's Revoke that becomes "Revoke it / Keep it", a panel's
    Disconnect that expands into Cancel and a confirmation, a dropped
    file's "Archive / Cancel"): wrap what a press could be answering in the
    kit's `InPlaceAsk`, which is the bar's own hold (`kit/pressHold`), held
    from the moment the question appears -- the buttons, and the question too
    where it can change while the same buttons stay (a second file dropped
    on the Bin). A question in a bar's acts or children needs nothing; the
    bar holds it.
    Read-only repository details offer navigation, not deployment actions.

## Applying them

- For UI/UX work, load the repository's `memql-ui-design` skill before coding.
  It connects these rules to Supervised Visual Composition and the available
  `frontend-design` skill. Installed plugin paths are machine-specific; the
  repository skill and rules remain usable without that plugin. The owner
  should not need to request a skill for each UI change.
- Keep the owner's preference for simple, minimal interfaces explicit in the
  design plan. Reuse MemQL's palette, typography, spacing and kit. Briefly plan
  the control and its placement, compare that plan with the requested behavior,
  then build and critique the rendered result.
- Represent one preference with one control. Dark / Light / System is one
  three-position toggle on a shared track with one moving selection, using
  moon, sun and monitor icons. It needs no visible heading or option labels;
  retain accessible names, tooltips, keyboard operation and visible focus.
  This does not remove the labels that identify form fields.
- Identity and cluster setup pages share `kit/EntryLayout`: the theme toggle
  stays at the upper left through sign-in, ownership setup, inference setup,
  verification, recovery, legal and error states, including the page shown to
  people waiting for an owner to finish setup. Reuse `kit/ThemeSwitch` and the
  stored OS preference; never add a separate selector to each form or to
  identity panels inside the OS.
- Sign-in and sign-out use one quiet `EntryPending` handoff in that frame,
  without the theme toggle (`EntryLayout preferences={false}`): the handoff
  shows for a moment on every reload, and a toggle there only flashes in the
  corner. Its mark is 86px and its text 24px (2x, Nov 20 2026), capped by
  `min(…, 23vmin / 6.4vw)` so it fits a 375x667 phone; the first-load curtain
  (`BootCurtain`) uses the same sizes so the two never jump.
  Keep same-origin authorization in the current document, preserve PKCE/state
  validation, and reveal the cluster destination after its initial facts arrive.
  Do not flash form skeletons, generic account pages, or the desktop on the way
  to setup. A bounded first-read wait must still let an unavailable readiness
  feed reach the desktop; subsequent refreshes do not reopen the entry loader.
  Keep the loading mark and one short visible line stationary, with a quiet
  opacity pulse. Reveal the destination after a bounded 160ms fade out; reduced
  motion stops the pulse and skips the visual delay. A reconnect never reopens
  this initial loading frame.
- The first load of a page wears one `BootCurtain` over that frame: the mark is
  the loading bar. It arrives dark, and each real step (signing you in, reaching
  your cluster, loading your desktop, ready) lights dots along one walk through
  the mark, each reached by a line from the dot before; any line whose dots
  (and any dot it runs straight through) are lit lights too, and the small dot
  outside lights last. Under the mark the current step reads in ink; finished
  steps slide down, shrink and turn muted. Then it blooms open with a soft edge
  onto the destination already drawn beneath, letting clicks through. It never
  invents progress, never shows again in the same page load, opens by itself
  after twelve seconds, and reduced motion removes it at once (Jesús, Nov 2026).
- Keep one contextual information button at the far right of the shared
  `TrailRow`, after Back and breadcrumbs, on desktop and phone. It opens the
  current page's help modal; until documentation exists, say “Documentation is
  coming soon.” Future help starts with a walkthrough video, followed by the
  option details. Publish section documentation with `PageHelp`; the shared
  page scope collects visible sections in order and excludes retained hidden
  pages. Dialogs own their help scope and preserve their draft when help closes.
  Do not repeat information icons beside individual settings.
  Keep essential permissions, download costs and destructive consequences in
  the flow where someone makes that choice.
- Add Machine keeps the shared wizard's steps-left/content-right layout and
  pinned footer. Use plain forward actions (“Continue”), keep automatic
  connection/check steps automatic, and distinguish returning to Machines
  (keep the token) from canceling setup (revoke it). Commands are full-row copy
  targets with visible “Copied” feedback; keep keyboard copying, manual
  selection and an honest clipboard-failure message. Put the standalone token
  behind a disclosure since the install command already includes it.
- Remove redundant labels, helper text, outlines and decoration. Keep copy
  when it explains a consequence or helps the current decision. A skill's
  general suggestions never override these repository rules or the brief.
- Editable collections, such as approved email domains, use an Add control
  and individually removable entries with validation and keyboard support.
  Do not require comma-separated input to manage a visible list. Explain the
  consequence of the collection once, and show it only for modes that use it.
- A secret typed once and never shown again, such as an API key, is a concealed
  `Input` (`conceal`). It is hidden as it is typed and is never written into the
  page's markup. It is a text field with autocomplete off, not a password field,
  so the browser does not offer to keep it. Say beside it where the value goes
  and that nothing shows it again. Hold the value in the one component that
  sends it, and nowhere else: not in a draft, the browser's storage, the page
  context or a step's answer line. Keep it through a refusal so it can be
  corrected in place, and drop it the moment it is saved.
- Accounts, people and groups use `MultiPicker` for searchable batch selection,
  using the same search-and-add row as Fleet sharing. Keep selections across
  search and paging, submit once with Add, and retain the draft when saving fails.
  Roles use the shared `RoleSelect` and `RoleTag`: human names, no numeric levels,
  tick stacks or rank ladders. Ownership is a separate transfer with its consequence
  stated before the final action; show the primary account explicitly.
- Sharing gives each shared resource (models, fleet workbenches) its own toggle
  in one section, with one divider between the two groups whatever their state.
  A group's Users and groups collection appears beneath its toggle only while
  that sharing is on; turning it off hides the collection and keeps the saved
  audience. Its search picker keeps checked choices until the plus action adds them
  together. Each recipient card has a live call count and named, icon-only
  pause/resume and remove controls. These actions save directly, show pending
  state and retain the saved value on failure with an explicit retry. Keep routine success
  receipts, usage summaries and empty-directory explanations out of this flow;
  describe draining calls and overlapping grants in the page's single help.
- An icon button's name is the browser's own tooltip, which the browser holds
  back for a second or more. Where a row of icons is read by hovering along
  it (the Files Head's picked-file icons), `IconButton tip="above"` draws the
  same name at once, above the icon, out of the pointer's way (Jesús, Nov 20
  2026). Other icon buttons keep the browser's tooltip.
- Build with the kit pieces; a surface needing a control the kit lacks
  promotes it on second use (`src/kit/controls.tsx` header) rather than
  respelling it locally.
- Judge at real size: the acceptance for any surface change under these
  rules is rendered screenshots, both modes, empty and populated -- not the
  diff. The audit that produced these rules was visual, and the drift it
  found had survived every code review.
- Check the changed interaction in the local app, including keyboard access,
  a narrow viewport and reduced motion where relevant. When local testing is
  requested, rebuild through the supported local path and verify the result in
  the requested browser before calling it ready.

### Human-facing terminal output

Apply the same restraint to installer and uninstaller output. Use the canonical
MemQL mark when it renders faithfully at terminal size; otherwise use the MemQL
name. Keep the command's purpose, current stage and final outcome easy to scan.
Progress should reflect real work; a small brand-specific animation may show
activity, but must not invent completion percentages or imply success.

Keep routine diagnostics in a local log, expose a verbose option, and print the
log path with actionable failures. Summarize what was installed, retained or
removed accurately, including partial completion and other cluster enrollments.
Respect non-interactive output, narrow terminals and plain-text/no-color modes.
These rules apply to human presentation; capability scripts retain their
structured stdout contract and send human logs to stderr.

## Details and settings content

Fleet's machine Details and Settings tabs are the reference for displaying an
entity's reported facts and its configuration. Apply this pattern when building
or revising comparable pages in other apps; keep their existing capabilities
and permissions. Use the shared `Details`, `DetailsSection` and `SettingRow` kit
components for this layout. They own the spacing and responsive alignment used
by Fleet, Cluster and Files' file Details page (José, Nov 19: "this is how
details should show up"; its Labels and Client are one short row each); avoid
app-specific copies of the same grid.
A details page shows details, not actions: no footer or action bar pinned to
it. Acts on the thing live where it was opened from (its icons and right-click
menu). A pinned footer belongs only to a wizard, the step-one, step-two flows
(José, Nov 20 2026: "this footer should only show up in the wizards ... it's
supposed to just show the details, not show actions").
For a machine, Details follows Equipment and holds what the machine reported:
connection advisories, System, Hardware, Connection, Features, Registration and
Reported labels. Settings is the last tab, after Activity, and holds only what
its owner can change: General, Electricity, Owner-only features and Sharing. Electricity uses the same
responsive settings grid: private service location, explicit verification and
lookup, cited utility/tariff choice, and separately sourced power estimates.
Keep precision and uncertainty visible; a zero subscription charge never
means zero inference cost. The street address is private owner input and must
not enter research goals or evaluation exports. Sharing uses
the same section grid, with a divider between the models and fleet workbench
groups and each users/groups collection shown only while its sharing is on; keep
write errors beside the section that caused them. There is no separate Sharing
tab. Equipment, the first tab, is a display-only overview: its model carousel
and app tiles are shown, not selected, and its arrows open Models, Apps and
Activity. Recent activity there lists the newest five Activity entries; its
arrow opens Activity and a row opens that entry's details.

- **Open, named sections.** Group related information under a `Subhead`, with
  generous vertical spacing and a single hairline between groups. Keep ordinary
  details visible without expanding accordions. Avoid nested cards, repeated
  captions and a separate container around every fact.
- **One alignment.** Keep the full-width `PageContent` bounds. On wide windows,
  place the section heading beside its body and align the label/value columns
  across sections using `Facts` and `Fact`. As the window narrows, move headings
  above their sections, then stack labels above values. Constrain individual
  fields to a readable measure; long data wraps within the available width.
- **Edits together.** Group entity settings such as rename, editable labels
  and removal in a clearly named section, separate from reported facts. Removal
  uses a borderless trash `IconButton` with an accessible name and tooltip.
  Keep its consequences and confirmation beside the action, preserve the shared
  confirmation hold and restore focus on cancel. Lifecycle actions that belong
  in an `ActionBar` continue to follow rule 12.
- **A length of time a tester shortens.** An authorized test wait (Email >
  Automations' wait steps, or an operator's Reviews > Settings wait before
  asking) is a number with a Days / Minutes `ChoiceRow`
  labelled "Wait unit", from `kit/durationUnit.ts`, so the two never drift.
  Switching to Minutes keeps the length of time (5 days reads 7,200);
  switching to Days rounds to whole days; a length saved in minutes opens in
  Minutes. Someone who may not change it sees the unit as text, not the switch.
  Reviews business users set whole days only; the engine also enforces this.
  An existing operator-set minute delay stays visible and unchanged during
  unrelated edits. **Change to days** asks for an explicit whole-day value,
  with no rounding or preselected replacement. This invitation age threshold
  does not change the operator-controlled automation schedule.
- **Quiet copying.** Offer copy where it helps: on values someone may need to
  paste elsewhere and would rather not retype, such as names, addresses,
  identifiers, versions, specifications, measured figures, labels and exact
  timestamps. Statuses, availability, yes/no answers, live counts and
  explanations are read, not copied, so a status page such as a machine's Apps
  offers no copy at all. Use `Fact.copyValue` or `CopyValue presentation="row"`.
  Text stays selectable with its normal cursor. Only the separate copy icon
  copies; clicking or hovering a value never changes the clipboard. Hovering a
  copyable row gives the whole row a subtle wash and shows its copy icon; other
  rows show none. Reserve the icon's space, reveal it with a focus ring on
  keyboard focus, and keep it visible on screens without hover. Confirm success
  on the icon and report clipboard failures beside the value. Dates copy their
  exact timestamps.
- **Readable, truthful data.** Copy exact timestamps behind relative dates;
  copying a key/value entry includes both. Missing measurements remain “Not
  reported” or “Not measured”, never invented zeroes or copyable placeholders.
  Keep live values current without replacing an edit in progress. Supporting
  explanations use `PageHelp` and the page's single information control;
  essential consequences remain beside the relevant choice.

The implementation reference is
[`MachineDetailsInfo.tsx`](src/apps/fleet/machines/MachineDetailsInfo.tsx), with
shared copy behavior in [`kit/controls.tsx`](src/kit/controls.tsx). Validate these
surfaces in every built-in theme, in light and dark, at wide and narrow window
sizes. Include long values, empty reports, hover, keyboard focus, touch,
clipboard success/refusal and reduced motion. Check actual rendered spacing
and overflow, not just whether the control exists.

Machine Model setup uses an assignment board: installed models beside task
targets and a shared memory estimate. Highlight only tasks assigned to the
selected model. Available tasks use a plain solid border with no accent fill;
clearing an assignment removes its highlight. Tasks unavailable to the selected
model use a muted dashed border. A valid drag target may highlight temporarily.
Tasks that cannot accept the selected model stay visible as read-only tiles,
without a click action, tab stop, hover treatment or accepted drop. Keep their
existing assignments and independent clear controls; do not offer an action
just to explain its predictable refusal afterward. Batch assignment follows
the same capacity and compatibility checks before its action is offered.
Clicking a model and task is the keyboard-accessible equivalent of dragging.
One model serving several tasks counts once. Keep capacity, unavailable-model
and bound-memory-search checks on every assignment path. The editor replaces
the Models overview while open and preserves a refused draft. Save setup and
Discard changes use one plain, right-aligned page action row outside the board;
there is no nested lifecycle footer or “Choose your setup” status bar.
An act withdrawn from that row leaves its room empty, so the others stay where
they stood. What arrives on its own while the editor is open (a failed read, a
download, a setup changed elsewhere) stands under the row, never above the board,
so nothing moves under a pointer aimed at it.
While a saved setup stands, Return to automatic comes first in that row. It asks
in place, naming the machine and what changes, and removes the saved choices.
Use suggested only fills the draft, so saving it keeps a saved setup's limits;
keep the two distinct, because the same picks saved are still a saved setup.
Installed model details and the machine catalog extend the same window trail:
Models → model, or Models → Catalog → model. Back returns one level along
that path, and the Models crumb returns to the overview. Neither destination
adds a separate Back button inside its content; catalog filters survive a
visit to a model and back.
Task assignments belong exclusively on the Assignment board. Machine model
details and the Model library show embedding-binding status without offering
their own assignment buttons. Existing corpus bindings remain protected.
Installed model details are informational: model facts, source notes and binding
status. Do not offer a Test section, chat prompts or performance probes here.

Small equipment, label and sharing collections share `kit/CardCarousel`: one or two
cards according to available width, explicit previous/next arrows and an
“x–y of n” counter. Paging never changes selection or intercepts the wheel;
off-page controls are inert and resize keeps keyboard focus visible. Routing
labels use `MapEditor`, with Label/Value search, a short creation instruction,
unique names, value editing and an icon-only trash action on each card. Only a
new name in Label mode offers creation. Preserve the parent's save moment,
keep refused drafts for retry, and use the existing live feed for updates.

Editable card collections share `kit/CardCollectionEditor` for their filter,
search and borderless add line, card opening target, separate icon actions and
loading geometry. Sharing follows the Routing labels setting row: the same muted
label at the left, search and cards in the right column. Its Share models switch
sits at the right edge, like the Remove machine action. Search can filter existing
access or add an existing user/group from the directory; it never creates an
identity. A card edits that recipient's sharing state, with direct pause/resume
and remove icons and live call counts. Keep drafts through heartbeats and prevent
an edit from overwriting a newer sharing decision.

Lending an API key uses the same editor (`ShareEditor`, with the thing being
lent passed as its `target`), so a second resource never respells the picker,
the cards or the retry. Its switch reads Lend this key. A card's figure is that
person's calls with the key this month, because a key has nothing in flight to
report and what its owner asks of a grant is what it cost. A group's card shows
no figure. A key is lent to named users and groups and never to everyone.

Routing label and sharing cards share a compact two-row layout and minimum
height. Put the name above the details, with sharing call counts in the middle
and pause/resume immediately before delete on the bottom row. Keep the whole
card's subtle hover/focus wash continuous behind its separate action buttons.
Page to one card when two would crowd the details or action targets.

Sharing's search is a multi-select picker: the first five eligible options,
then a Load more row that reveals five more. Search the full directory before
paging. Checked selections survive filters, searches and reopening; show one
`N selected` indicator and enable the plus action only with a selection. Files'
share view shows the selection as removable chips inside the search box instead,
like an email's "To:" line, and keeps the count for screen readers only (José
and Jesús, Nov 20 2026); Fleet keeps the visible count for now. Commit
the selected batch in one write, retain it on failure, and exclude entries that
already have access. Options toggle checkmarks and never save on click.
Use `kit/AnchoredPicker` to join the popup to the text field, escape scroll and
transform clipping, follow the field as its window moves, and flip above when
space below is tight. The list is never narrower than 240px (within the
screen), so a field squeezed by a half-desk window still shows whole names. Keep keyboard position distinct from checked state.

## Record lists

App record collections use `RecordList` and `RecordRow`, the Deployables list
pattern. **No toasts, chips or badges inside a row or a card** (the owner,
2026-11-04): a row's facts are quiet text, and its state is the kit's one
state word, drawn only when the list mixes states. A list whose tab already
names the state -- Reviews' Waiting -- draws none, because every row would
say it again. `LiveList` already provides the list container and arrival semantics.
Use the row's `actions` slot for independent controls, outside its opening
button, and `Subhead.meta` for subordinate collection counts. Static collections
can use `RecordList as="ul"` to retain list/listitem semantics. The repository
chooser uses this same anatomy, with selection state and grouped counts. See the
[coverage inventory](qa/list-coverage.md) for specialized grids, trees and
workflow surfaces that retain their interaction model.

Loading record collections use `RecordListSkeleton`, with the same row geometry
and an accessible loading status. Reserve the initial list area to avoid panel
jumps, respect reduced motion, and keep already loaded rows visible during
refreshes. Loading and failed reads must never look like an empty collection.

Every list loads its next page on scroll (`NextPage`), never behind a "Load
more" button. The request is the end of the list coming into view, and while
the page is out the list's own skeleton rows stand where it will land, so
nothing beneath the list moves and the rows already read stay put. A failure
stays in that same place, in the engine's words with **Try again** beside them,
and does not ask again on its own: scrolling past a refusal is not a request to
be refused again. The end is said once, "End of list", and only after the list
grew; a list that fitted on its first page has no end to announce. `NextPage`
also backs existing `LoadMore` imports; those no longer render a button. A feed that also says how far it has got (`progress`, its
row count or cursor) is asked again at once when a page arrived and the end is
still in view; after a page that brought nothing, or from a feed that does not
say, the end has to leave the view and come back first, so a list never asks
in a loop. Parked windows, hidden browser tabs and recovering feeds do not
ask for more. A filter or session change gets a fresh continuation state; a
late old read cannot mark the new list complete.

### Loading is the shape of the content, never a message

This applies to **every app**, including tabs, entity details, dialogs, widgets,
and inline values. Cluster's Mesh and Agents lists establish the visual pattern:
quiet empty shapes in the places the content will occupy. Do not paint
"Loading", "Reading the trail", "Asking the cluster", or equivalent fetch copy.

- Use `RecordListSkeleton` for collections, `ContentSkeleton` for details,
  forms, metrics, maps, and conversations, and `InlineSkeleton` for a value in
  an otherwise complete row. Match the destination's geometry and reserve its
  space; avoid showing a blank or editable default form before its read resolves.
- Keep loading descriptions screen-reader-only, with `role="status"` and
  `aria-busy`. Shapes have no focus targets, use the shared neutral tokens,
  and stop animating under reduced motion. Never pulse the whole window.
- Preserve loaded rows and drafts during refresh. A refresh must not replace
  usable content with skeletons or add a visible fetching caption. Keep the
  refresh control's name stable while its busy affordance is active.
- Render a real empty state only after a successful empty read. Render failures
  and disconnections explicitly, with recovery when available; a skeleton must
  never conceal an error or imply that a disconnected read is progressing.
- A running operation is different from fetching a page. Model pulls, builds,
  approvals, dictation, and Ask inference retain meaningful status and progress.
  Ask's reverse response estimate measures actual inference, not page loading.

Audit inventory: [loading and navigation coverage](qa/loading-and-navigation.md).

### Returning to the app and connection recovery

Use the same recovery behavior on desktop, tablet and phone. A short transport
interruption is normal lifecycle recovery: preserve mounted content, drafts,
selection, scroll and focus. Do not show raw transport errors or replace the app
with a logo, modal or loading screen. After two visible seconds disconnected,
the shell's shared `ConnectionNotice` shows a quiet spinner and “Reconnecting…”.
After thirty seconds it offers “Can’t reconnect” and **Retry connection**;
automatic recovery continues. Hidden time does not consume the visible grace
period, and reduced motion keeps the cue without spinning it.

On a phone the notice stands on the header's own line, after the title, and adds
no height, so nothing in the header or under it moves. A line of its own moved every
page under the finger. The title gives way to it and cuts off its own end, the
notice cuts off only when nothing else is left to give, and Sign out keeps its edge
with whatever room is left between it and Retry. **Retry connection** reads “Retry”
there, because the whole name does not fit beside a title, and keeps its whole name
for assistive technology. Everywhere else the notice floats.

A feed that falls behind says so on its page's heading line (`kit` `HeadNote`),
never as a block above the content. It arrives on its own, whatever the person is
doing, and a block moves the page under the pointer. The note takes only the room
the line has left and cuts off its own end, so the line keeps its height, and a
heading that sticks keeps it in view. Whatever the page withdraws while it is behind
keeps its room, so what stands below holds still.

Recover reads after subscriptions return and on the shared `onAppResume` signal
(visibility, focus, network return and restored pages). Coalesce event bursts;
do not poll healthy subscriptions or replay user actions. Reconcile Ask by its
original request and run identity, including missed needs-input handoffs.
Real refusals and uncertain saves still need an actionable local error and their
original retry receipt. Connection recovery never means a save succeeded.

## App overviews

Overview is the shared summary destination. Use `kit/Overview` for the header
and measured statistics, and `OverviewBreakdown` for a current distribution.
Each app supplies facts from its existing authorized reads; unavailable values
use `Figure` absence semantics instead of zero. A count the engine stopped at
its window is a floor (`countFigure`, from the SDK's `Result.count()`) and
reads "5,000 or more", never as exact; a sum with a floor in it is a floor
too. Only draw activity history when
a real time series exists. Keep record lists and editors in their own sections.
Four figures stand in one row, then two; five stand in one row while each label
fits on one line, then three, then two; eight stand as two rows of four, then
four rows of two.

Maps and navigable diagrams use `MapCanvas` for their SVG viewport and
`MapHeading` when a title is needed. `MapCanvas` owns top-right zoom and reset
controls, initial fitting, resize behavior, drag/pinch, keyboard navigation
and the distinction between dragging and selecting a node. Apps supply the
drawing, its dimensions and its selection actions. Reset fits the current
content. Wheel scrolling belongs to the page; there is no wheel-zoom option.
Node-specific keyboard navigation takes precedence over canvas arrow keys;
focusing an offscreen node brings it into view without changing zoom. Keep routine map
instructions in the shared page-help control described above, without adding
another information icon. Errors and stale-data notices remain visible.

Fleet and Deployables adopt this composition first. Other apps can reuse these
components as their overview data is added, without changing their workflows.

### Statistics

Statistics are drawn with the kit's statistics pieces and nothing else
(`kit/statistics`, from the website and email statistics design, 2026-11-08):
`StatFigures` for the figure row, `TimeChart` for the one chart, `RankedList`
for a dimension's leading values and `PeriodControl` for the period, with
`kit/format`'s `formatCount`, `formatRate`, `formatBytes` and `formatMoney` for
the numbers. `formatMoney(currency)` writes an amount in its currency's own
decimals ("€1,204.50", "¥1,200"), keeps a sign below zero and never signs a
zero. The value axis of a money chart writes its whole steps without decimals
(`formatMoneyAxis`, handed to `TimeChart` as `axisFormat`: "€1,000"), while the
readout, the summary and the figures keep the currency's decimals.
The client picker is `ScopeControl` over `useClientScope`, which live with the
account concept (`apps/accounts`): the kit is the shell's vocabulary, and a
client picker is one domain's surface. A deployable's Statistics, the
Deployables Overview's Websites and the Email Overview are built from these
and draw no figure row, chart or ranked list of their own; a piece a second
page needs is promoted into the kit, as `TimeChartSkeleton` and `RankedList`'s
`control` were. These are the real time series the Overview rule above asks
for, and an Overview that is its app's statistics hands `StatFigures` to
`Overview` as its `figures`, so the page has one figure row, not two.

- **The controls stand at the right of the heading that owns the figures, and
  stay quiet.** `ScopeControl`, then `PeriodControl`, both the kit's quiet
  select (`Select tone="quiet"`), in the Head's actions (a deployable's
  Statistics, the Email Overview) or a Subhead's (the Websites section). A
  period reads "Last 30 days", the way `SortControl` reads its order, and the
  control offers only what its read answers: Email has no 24 hours, because
  its facts have days and no hours. Each app remembers both choices in its
  settings document. `ScopeControl` is drawn only when there is a choice --
  a session that reaches every account chooses All clients or one
  organization (never a person since client approval), a person in several
  organizations All my clients or one of theirs -- and a member of one
  organization sees no control and no other client's name. It is
  presentation: the read narrows on the server.
- **The figure row chooses what the chart draws.** `StatFigures` is one
  radiogroup, a single tab stop the arrow keys move, and the checked figure is
  the chart beneath it. A figure its series cannot draw stands as a plain
  figure, never as a choice that changes nothing.
- **A change is drawn only against a period that can be compared with.** A
  figure's change ("+12%", "New", "No change") is against the period of the
  same length before it, and only when that period began on or after the first
  measured day (`previousComparable`). A previous period that began before
  measurement adds up its unmeasured days as nothing, so every change against
  it would overstate growth: then no figure carries a change and no chart draws
  the previous line. Twelve months have no previous period, because the months
  before them are past what the statistics keep, so they draw neither. A floor
  ("5,000 or more") has no change either.
- **Not measured is a dash with its reason, never a zero.** An unmeasured
  figure is `Measure`'s em dash with its reason a hover away ("Nothing has
  been recorded yet."), and a rate with nothing to divide by is a dash, never
  0%.
- **A chart is drawn only from a real series.** `TimeChart` draws the buckets
  a read answered: the current period as a line with a soft fill, the previous
  as a faint dashed line at the same offsets. A bucket nothing measured is a
  gap where the line stops and starts again, never a zero, and a lone measured
  bucket is a dot. With no series there is no chart.
- **A store's buckets are its own days.** Buckets are labelled in UTC, the
  day the statistics turn over on, and never in the reader's own zone. A
  store counts its days in its own time zone, so a page that reads a store
  hands `TimeChart` that `timeZone` and the axis, readout and summary name each
  bucket as the store's clock showed it. On the night the clocks go back the
  repeated hour is two buckets that both read 01:00: that is what the clock
  showed.
- **A figure that can be below zero is drawn below the zero rule.** A net
  figure a day of refunds outweighed scales from a round floor under zero to
  the round top. Its fill runs to zero, not to the plot's bottom, so a day
  below zero hangs beneath zero, and the rule at zero reads a step stronger
  than the other rules: it is the one rule the reader needs to find. With
  nothing above zero, zero is the top and the line hangs from it. Each value
  label stands on its own rule, because the steps below and above zero need
  not be even, and a step whose rule would sit within a label's height of
  another's is left out: zero first, then the top and the floor, then the
  halves. A figure that cannot be below zero keeps the axis from zero.
- **Loading is the chart's shape.** While a read is out, `TimeChartSkeleton`
  stands in the chart's place with its head, plot and time axis, and the
  figures and lists are their shapes (`loading` on `StatFigures` and
  `RankedList`); a refresh keeps what it has. A refused read says so in the
  engine's words and keeps saying so while it is tried again: a shape never
  stands over an error.
- **A list's own control stands under its heading.** What chooses the rows of
  one list -- Devices' Device, Browser and OS -- is `RankedList`'s `control`,
  between the heading and the rows, so the heading lines up with the list
  beside it and the control reads as that list's.
- **A list of a whole set says when it shows fewer than the set.** A ranked
  list shows the leading eight. Where its rows stand for every member of a set
  the figures above add up -- every website, every client in scope -- and
  there are more, it opens the whole list as a page under the trail ("All
  pages", never a pop-up) or says so in its quiet last line, its `footer` ("The
  8 busiest of 23 websites."): eight rows under figures that add up
  twenty-three read as all of them. A list of leading values -- sources,
  countries, top campaigns -- is the leaders by name and needs no such line.

### A tab is a different kind of thing; a subset is a filter

An app's section tabs are its NOUNS. Fleet's are machines, policies, the model
library; Deployables holds **deployables**, while Pipelines holds
**repositories**, **changes**, **runs** and **releases**. A slice of one noun
-- standalone ones, the ones from a zip, the live ones -- is a question asked of
a list, and belongs behind `Refine` (rule 2), not on a tab.

Sibling views **inside a page or an entity** use the shared `LocalTabs`, directly
below that page's heading and above its content. Fleet's Model Library
(Available models / Catalog / Inference sources) and machine details are the
reference. The owner's word (2026-11-04): a selected page whose sub-pages are
reached through icons in its heading draws them as these tabs instead, the
way a machine's are -- a store's Reviews is Waiting, Published, Decision log
and Settings, and one review is a page opened from a tab, under its trail. Keep the app's top-level section tabs in `AppFrame`; do not add a
second app-level tab bar or disguise page navigation as radio preferences.
Local tabs keep one active view and scroll horizontally in a narrow window.
The active view uses the theme's soft accent fill and a solid accent underline;
selection must remain clear in every theme's light and dark mode, without
depending on a near-identical surface color. Keep keyboard focus distinct.
Filters stay in `Refine`, saved choices stay
form controls, and ordered workflows keep their rail.

Deployables used to draw both nouns in one list: a source was a row with its
apps indented beneath it, then a "Standalone" heading over the rest. A tree
inside a list, with two row types and an order that followed origin rather than
anything a person was looking for; the owner's word was "I really hate that
combined list". Keep two lists in the same row language (`RecordRow`), with distinct ownership:

- **Deployables** is every deployable, flat. A row is there because it has an
  address of its own. Where it came from is a FACT ON THE ROW (the source's
  name, "Zip", "CI", "Built in") and a facet in Refine -- never a heading over
  it and an indent.
- **Pipelines → Repositories** is the single configured repository catalog. Each row shows its
  GitHub identity, organization or personal target, repository and tracked
  branch, alongside the separate MemQL owning account. Credentials and saved
  installation bindings provide access metadata rather than separate list
  entries. There are no sibling Repositories or Accounts pages. Pipelines Settings manages
  personal GitHub accounts; Repositories manages the saved combinations. A source's detail
  holds its access, settings, apps and history. ZIP-backed apps remain in
  Deployables and retain their existing detail and lifecycle controls.
- **Every listed source is summarised by everything it made.** A
  source whose analysis was refused has made nothing and is still a source:
  this tab is where somebody looks for it to try again. A search is asked of
  the SOURCE (its name, where it lives, what it made) and never trims the
  summary of one it kept; archived is the source's own status, not one of its
  apps'. The list has its own fold for this (`foldSources`): read as a filter
  over the deployables list's answer it inherited that list's questions, and
  showed three of five seeded sources.
- **Remove source changes catalog visibility only.** It hides the configured
  repository from Repositories and saved choices while preserving its grant,
  installation binding, package ID, automatic updates, deployables and history.
  Add repository registers, reuses or restores the same authorized configuration
  atomically; it does not borrow a different identity's or MemQL account's
  history. Archive remains the distinct lifecycle operation. Add repository
  uses the shared left-step wizard; Pipelines Settings can also add,
  reconnect and disconnect personal GitHub accounts.
- **Disconnect GitHub changes repository access only.** Saved sources,
  deployables, deployed files and serving sites remain intact and online.
  Successful disconnect returns to Settings and removes the account from
  both Settings and Add deployable's account choices. There is no disconnected
  detail page or Reconnect button; the shared plus action adds it again. Fetching
  future source updates requires an active connection. Disconnect never
  archives a package, removes a source or uninstalls a hosted app.
- **What belongs to the source is said on the source, once.** A run parked at a
  source's gate is "Review needed" on that source's row and on its page's bar,
  with Review beside it -- not repeated on every deployable the source made. A
  gate over apps that already have their addresses has no address to ask for:
  the Address step reads as answered, and Deploy is on Review.
- The trail keeps the way in: `Deployables > storefront`, or
  `Pipelines > Repositories > acme/storefront` for source management. Opening
  a deployed app crosses into Deployables; a contextual repository link returns
  to Pipelines when permitted.

Shared repository and deployable components keep one data model. Their app
surface decides which controls belong there. Deployables may show repository
facts, but repository, run and release management belongs in Pipelines.

### A readable account of a goal

Nexus starts with the person’s goal, its current action or blocker, and a large
readable journey. Each action has a plain title, observed outcome and text state.
Show a reason only when one was recorded. Selecting an action reveals that
reason and recorded usage in the same viewport; at narrow widths the selection
precedes the journey. Fold long completed prefixes while preserving the recent
and current work. Technical references, execution evidence and the dependency
map remain available in clearly named disclosures. Unknown usage is “Not
reported”, never zero; abbreviated token totals represent reported values.
Routine pipeline attempts are available through a filter, not mixed into the
default list of user outcome goals.

Cluster owns installation health, runtime, data, updates, logs and settings.
Related runtime views use local tabs. Pipelines owns repository delivery and
publication. Cluster Updates owns the explicit installation choice: prepare a
draft configuration proposal, observe its reviewed merge, prepare the exact
installation plan, then apply it. No successful check or published candidate
silently changes the selected installation release.

### Windows on a desk: window, borderless, full screen

Owner-set (Jesús, Nov 18-19 2026). A desk holds at most two apps, and
placement is computed, never dragged freehand or resized (`system/placement.ts`,
`system/desks.ts`).

- **Window mode exists only for an app alone on its desk.** A newly opened app
  that is alone opens as a centred window.
- **Every window reaches down to the dock** (Jesús, Nov 20 2026, Draft B):
  a window, a borderless one and a split pair all stop 4px above the dock's
  top edge (`DOCK_GAP`; 16px until Jesús closed it on Nov 20), so the dock
  never covers anything and no empty strip is left under an app. Full screen still covers the dock.
- **Borderless** (`maximized`) fills the area above the dock; the dock's band
  stays, and so does the title bar. **Full screen** covers the viewport and
  hides the dock and desk dots, and it keeps its desk to itself: no second app
  joins a desk holding a full-screen window, minimized or not.
- **Two apps on one desk always split the borderless area**: each takes
  exactly half, edge to edge, no gap and no rounded corners, whatever mode each
  was in. A second app opened next to a lone borderless one joins that desk.
- **The size button** (one icon in the title bar). Alone: window → borderless
  → full screen → window, all on the same desk. Sharing a desk: straight to
  full screen on a new desk of its own, and pressed again back to its half if
  that desk still has room. Its label always says what the next press does.
- **Double-click the title bar** (the app's logo or the empty bar; its buttons
  and the app picker keep their own job). It never makes full screen: only the
  size button does, from borderless. Alone: window ↔ borderless. Full screen:
  back to a window on the desk it is on. Half of a pair: borderless on this
  desk, and the other app moves to a new desk right after it, as a window.
- **Drag to a side** (pointer within 24px of the left or right edge) lights
  that half. Dropped there, a window with a partner takes that side. A lone
  window rests on that half as a window (out of borderless or full screen),
  and the other half stays empty, the desk and its icons showing and usable
  there (Jesús, Nov 20 2026). With apps open on other desks, the empty half
  darkens and offers them as app icons: a pick moves that app into the empty
  half (out of full screen first); Escape or a press anywhere but an option,
  the darkened half included, fades the options away and leaves the half
  empty. With nothing else open there is no picker.
- **A lone window resting on a half** stays there until something moves it.
  It counts as a window: its size button makes it borderless (the label says
  so), and so does a drag to the top. A drag to the other side moves it to
  that half. A second app opened on, thrown to or brought back to its desk
  fills the empty half; while it shares, the pair's order decides the sides,
  and when the partner leaves it stays on the half it then holds. Like every
  window placement, it is session state and does not survive a reload.
- **Drag to the top** (within 24px) lights the whole area and makes a lone
  window borderless on its desk. A pair is already borderless and stays as it is.
- **Desk icons reach the same line.** The icon grid's rows run down to where
  windows stop (`DEFAULT_PLACEMENT.dockReserve` above the bottom), so an icon
  drags as low as a window reaches and never sits under the dock
  (`gridForViewport` in `chrome/state.tsx`; Jesús, Nov 20 2026).
- Snap highlights and the picker are static fills. The one motion is the
  picker's fade when it is dismissed (`--os-duration-fast`), which reduced
  motion removes: the options simply go. The phone layout has no desks or
  windows.

### The desktop scales with the screen

Owner-set (Jesús, Nov 20 2026). The whole desktop -- windows, dock, icons and
text -- grows with the screen: scale = screen width / 1440, never below x1,
capped at x1.5 (`system/scale.ts`, `SCALE_BASE_WIDTH` and `SCALE_CAP`). A
13-inch laptop stays x1, Full HD is x1.33, a 1440p monitor x1.5; past the cap
a bigger screen only adds room. It is CSS `zoom` on the page, so every rule
here is written in the desktop's own pixels and needs no change. Two things
do: a length measured from the browser (a pointer position, a
`getBoundingClientRect`) is in screen pixels and is divided by `osScale()`
before it becomes a style, a scroll position or a grid cell; and a viewport
unit is written `calc(Nvh / var(--os-scale, 1))`, which a test enforces.

### One trail row, and the window draws it

Every window carries exactly one trail row (`kit` `TrailRow`), drawn by the
window frame directly UNDER the section tabs. It is in the same place in every
app, and it is always there. **The order is the hierarchy:** the tabs choose
the section, and the trail is depth within it. Drawn above the tabs it read as
though `Deployables > MemQL OS` outranked the Deployables tab that is that
crumb's own parent. A window with a single destination has no tabs, and the
row sits under the window header.

**A heading publishes; it never draws.** Use `Head`'s `breadcrumbs` and `back`
props for local drill-downs exactly as before -- inside a window they are
PUBLISHED to the row rather than rendered beside the title. This is what makes
a second trail impossible rather than discouraged. It used to be a convention
each app had to honour, and Fleet showed two, because a `Head` handed an
explicit `breadcrumbs` prop drew them whether or not it was the window's
primary heading. Do not add a back button or a breadcrumb block anywhere in an
app body. Outside a window (a section rendered alone) there is no row, and
`Head` keeps its inline navigation so it still works.

The row reads, left to right: **Back, a hairline, the trail.** It is 40px
tall, the same as the window bar above it.

- **Back is first, and the hairline is a boundary.** 21px separates Back from
  the first crumb (10, a 1px rule, 10) so a cursor aimed at one cannot land on
  the other. Left of the rule is history -- where you came from. Right of it is
  hierarchy -- where this page sits.
- **Back is always drawn, inert at an app's root.** Rule 12's "absent, never
  disabled" governs the ACTS of a lifecycle, where a disabled control promised
  something the server refused. Navigation runs the other way: a Back that
  appeared on the first drill-down would shove the trail 51px sideways under
  the cursor. The slot is fixed so the row stays a stable target.
- **The current page is never the part that is cut.** A trail wider than its
  window is pinned to its END: the beginning slides out of view and going back
  brings it home again. It is a real scroller with its bar hidden, not a clip,
  so a crumb reached by keyboard scrolls into view instead of taking focus
  while invisible. No single crumb may crowd the rest: ancestors cap at 28ch,
  the current page at 44ch, each with its full name on hover.
- **The current page is never a link**, whatever handler it carries: there is
  nowhere for it to go.

`PageNavigationProvider` still gives the trail to the first VISIBLE heading in
document order, so parked panes and secondary headings cannot claim it. A
page's own `back` wins; then the window's section origin; then the nearest
ancestor crumb that goes anywhere, so a page that names a clickable parent
never leaves Back dead.

A workspace toolbar above an inspector sets `navigation={false}` so the
inspector owns the page trail. Section breadcrumb jumps consume the intervening
history; peer tab navigation starts a fresh path. Existing forms retain their
own cancellation and completion callbacks through the shared back prop.

### Returning to the same position

Back and breadcrumbs restore the position last read in that window, including
independently scrolling panes. Tabs and ordinary links start at the top, even
when revisiting a page or clicking its already-selected tab. This starts a new
visit: a later return restores the position read since that reset. Merely showing
a retained window preserves its position.
The shared `PageNavigationProvider` owns this behavior on desktop and phone;
apps must not implement scroll restoration in effect cleanup or reset scrolling
on return. Capture happens while the outgoing content is still visible, before
replacing it can clamp the scroll position. A short loading state retains the
saved target until content arrives. Scrolling or keyboard navigation gives control
back to the person and cancels a pending restore. Restoration is immediate and
never animates or moves focus.

Give record headings a stable `Head navigationKey` when their names can change or
repeat. A workspace with nested views sharing a heading declares its stable view
identity through `usePageScroll`. Plain pages use their section and local trail.
Independently reordered scrolling panes may declare `data-os-scroll-id`; dialogs,
inputs and surfaces with `data-os-scroll-ignore` retain their own scrolling rules.
Positions are isolated per window, bounded in memory and discarded on close.
Shared return controls declare `data-os-scroll-navigation="restore"`; shared
tabs declare `"reset"`, including the desktop and phone section selectors.
Apps use these controls rather than managing offsets themselves.

### One wizard for adding

Pressing an Add control runs a wizard (`kit` `Wizard`), whatever is being
added. There were three flows and they did not match: a deployable opened a
horizontal numbered stepper over an indented form, a machine opened a second
stepper numbered differently inside a bordered card, and a domain opened one
text field with its own button while the setup that followed lived on another
page. One component now, and its shape is the first-run gate's -- the orb, the
title, one sentence, then a column of steps -- because that was the one guided
surface in the shell that read as a single thought.

- **It takes the window** (rule 9). The first version stood in the gate's
  centred 38rem column: in a wide window that painted a third of the pane and
  left the rest empty, while the one thing on the page that wants width -- a
  DNS record's value -- wrapped inside it. Given room (`SPLIT_AT`, 760px of
  pane) the wizard is TWO PANES on the list page's own gutters: the steps on
  the left, still a vertical rail and now standing still, and the open step on
  the right with the rest of the width, headed by its name.
  Without room it is one column with the open step's body beneath its line.
  That is a different place in the tree rather than a different style, so it
  is measured (`kit/useWide`), not left to a container query. **Width is for
  what needs it:** records, tables and commands take the pane; a sentence
  keeps a readable measure and a field keeps a field's width.
- **Side by side, the accented name is the step on the stage.** The mark says
  how far a step has got; the name says where the person is. They are the same
  step nearly always, and not when an answered step is still showing -- choose
  a repository and the stage went on saying "Repository" while the rail lit
  "Review". A stopped step keeps its own colour wherever the person is.
- **One question a step.** A step that asks three things is three steps. The
  add-a-deployable wizard's Source step used to be the kind of source, then
  two loose buttons (connect GitHub, or use a token), then a second stack of
  cards about updates, with a picker and three fields arriving in between --
  the owner's word was "overcrowded". It is two steps now: **Source** is the
  choice and nothing else, and the step after it is NAMED BY THE ANSWER
  (Repository, Zip, Your CI) and holds what that answer needs. Repository
  creation uses GitHub alone; it does not ask someone to choose a connection
  mechanism. A question that
  only makes sense once another is answered (what happens when something newer
  lands) waits until it is.
- **A step that is one choice is answered by choosing.** There is no Continue
  to press after the only thing on the page has been answered: the wizard
  moves on to the step the answer names, and the answered step folds to a line
  that can be opened again to choose differently.
- **A step's forward act is on the floor even when it leaves the wizard.**
  "Connect GitHub" is the Repository step's forward act, so it is the floor's
  button, not a button in the step. The step says what it needs (a first
  connection, a fresh one, nothing) because only the step has GitHub's own
  answer about the grant; the page draws the act.
- **A step knows before it offers.** An act that cannot work is not offered and
  then taken back. The Repository step used to offer Connect GitHub on every
  cluster and learn from the refusal that this one had no GitHub App -- then
  swap itself for a notice telling a cluster owner to ask an operator. It asks
  first now, with a read that writes nothing, and offers what can be done:
  Connect where there is an app, Set up GitHub where there is none and this
  person may register one, and for anybody else no act at all -- the step says
  who can set it up. "Not known" is not "no":
  when the question goes unanswered the old offer stands, and the refusal
  still lands in place.
- **Deliberate navigation brings the next question into keyboard reach.** After
  a footer action or a rail choice opens a step, the shared wizard focuses its
  first input or choice. Background progress never takes focus from the user.
- **The orb names the subject.** The gate wears the MemQL mark, because what is
  being set up there is the cluster. An add wears the thing being added: a
  globe, a machine, a rocket. Same circle, same theme tokens.
- **The title is the control's own words.** "Add a machine" opens "Add a
  machine". An act keeps its name through the whole flow, so a refusal says it
  "was not added".
- **Steps are the rail, vertical, at page scale** (`Rail` `scale="page"`), with
  the rail's closed state set: a check is done, a held ring is waiting on you,
  a pulse is the cluster working, a dimmed ring is not reached. **Every step
  says what it is** (memql#6214): its name, and one muted line beneath it --
  a subtitle of a few words, about 40 characters at most, saying what the step
  does, reached or not. Once the step is answered its answer takes that line,
  so a person still reads back what they have said; the two are never stacked.
  A rail of bare names said nothing to somebody deciding whether to begin. The
  stage is headed by the open step's name alone: what the step is sits on the
  rail's line beside it and is not said twice. One step is always open, and
  its body sits on the text edge with the rail's thread down its left side:
  there are two left edges on the page and no box.
- **The floor is the action bar, and it says whose turn it is** (rule 12). The
  state in words on the left; on the right the way out, then the ONE forward
  act, primary last. **The forward act lives nowhere else** -- a step's body
  holds what is being answered, never the button that moves on. An act that is
  not legal yet is absent, and the words on the left say what is missing.
  This includes recovery: failed machine checks offer **Back** and **Retry**
  in the footer; a missing model offers **Download models** there. Check
  content explains the result and any manual repair, without another action
  button. Back returns to Machines and keeps the registration. While a check
  runs, hide Retry; offer Done only after every required check passes.
- **A wait is visible.** When it is the cluster's turn (`tone: "busy"`) there
  is no forward act, the bar's top hairline becomes a moving thread, the dot
  becomes a spinner, the state takes the accent, and `meta` carries the measure
  of the wait ("0:42", "checked 40s ago") -- the one place text that ticks
  belongs (rule 12). Waiting for a record somebody has not created
  yet is a wait and is drawn as one, not as a failure. Reduced motion keeps the
  held line and the held dot.
- **The floor has two verbs and one button.** *Cancel* undoes the whole thing:
  before anything is written that is simply going; after, it REMOVES what was
  made (the binding, the token), so it asks first, by name, in the bar
  (`confirm`). *Leave* goes and everything stays -- the cluster keeps working,
  and the thing's row opens the wizard again where it was left. *Done* when it
  is finished. **Only one of them is ever a button.** The act is the button;
  whatever stands beside it is a text action (`Act.text`) -- Cancel, Keep,
  Done beside Go live. Two buttons side by side ask to be weighed against each
  other, and a way out is not the same kind of thing as what happens next.
  While the cluster works there is no forward act, so Leave is the button and
  Cancel the text beside it. A flow with no act that undoes it (a deploy that
  has started) offers Leave and does not call it Cancel.
- **A wizard can be come back to.** Until the thing is finished its row opens
  THE SAME WIZARD, at whatever stage the cluster has walked it to -- never a
  second surface with its own look. There were two for a domain, and the owner
  found the seam within a minute of binding a real one: Leave, click the row,
  "now it looks completely different". What a wizard follows is the row the
  cluster sends, found by the thing's natural key (a hostname) as well as its
  id: the reply to an add and the graph row are two egress seams, and they do
  not promise to spell an id alike.
- **A step that can be done early can be opened early, and says so.** The DNS
  records are created in the same place as the ownership record and checked in
  the same pass, so they open while ownership is still waiting, and the line
  reads "Can be created now; checked together with ownership". A step that
  looks reachable for no stated reason reads as a bug.
- **Adding only.** Once the thing is finished it has a page of its own, and
  that page is where it is read and changed by whoever may. Nothing in a wizard
  edits.

Shared numeric balance controls use `kit/WeightSlider` so the track, recommended marker, disabled state and keyboard behavior remain consistent in Routing and machine Apps.
