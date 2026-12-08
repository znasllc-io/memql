// What this cluster's refusal codes mean, said once.
//
// ===========================================================================
// KEYED BY CODE, RENDERED AS A SENTENCE, AND NEVER INVENTED
// ===========================================================================
// The engine's refusals are stable machine-readable codes
// (component/packages/refusal.go), and the OS renders a sentence for the ones
// it recognises. The rule that matters is the one the Deployables app already
// states for publish refusals: an error carrying NO known code keeps its OWN
// message. Inventing a friendly sentence for an unknown failure is how a real
// fault gets mistaken for somebody's mistake.
//
// Where the server's own sentence already names the specific thing -- which
// path was missing, which domain collided, which deployables are still serving
// -- it is rendered VERBATIM and this table supplies only the HEADLINE. A
// paraphrase would drop the one fact that helps.

export interface RefusalCopy {
  /** The headline: what happened, in the reader's terms. */
  title: string;
  /** What to do about it. Empty when the server's own sentence says. */
  next: string;
}

const COPY: Record<string, RefusalCopy> = {
  repository_identity_unavailable: { title: "GitHub could not confirm this repository", next: "Check the repository connection and try again." },
  repository_write_not_authorized: { title: "This GitHub identity cannot approve changes to this repository", next: "Request approval from the repository’s maintainer." },
  repository_owner_push_not_authorized: { title: "This change cannot be landed directly", next: "Check your GitHub write access and the repository’s pull-request settings, then review the proposal again." },
  source_connection_unavailable: {
    title: "This Source is no longer available",
    next: "Return to Source and reconnect or choose another.",
  },
  source_repository_mismatch: {
    title: "This repository belongs to another Source",
    next: "Choose its Source, then choose the repository again.",
  },
  repository_not_accessible: {
    title: "This GitHub account cannot read the repository",
    next: "Check its access at GitHub or choose another Source.",
  },
  organization_required: {
    title: "An organization is required",
    next: "Choose the organization that owns this deployable before publishing it.",
  },
  organization_forbidden: {
    title: "This organization does not permit the action",
    next: "",
  },
  package_manifest_missing: {
    title: "This source has no package manifest",
    next: "A package is a tree with memql-package.yaml at its root, describing what to deploy. Add one and try again.",
  },
  package_manifest_invalid: {
    // NOT "could not be read". Five of this code's six sentences are about a
    // manifest that read perfectly and says something this cluster will not
    // accept -- no formatVersion, a formatVersion it does not know, no name,
    // a deployable with no name, two deployables sharing one name. Only the
    // YAML error is a reading failure, and "not valid" covers that one too.
    title: "The package manifest is not valid",
    next: "",
  },
  deployable_path_missing: {
    title: "A declared app is not in the source",
    next: "",
  },
  deployable_kind_unknown: {
    title: "A declared app has a kind this cluster does not serve",
    next: "",
  },
  deployable_binding_missing: {
    // THE MANIFEST'S problem again, and only that. This code carried TWO
    // conditions until the engine split them: a storefront declared with no
    // binding, and an app with no hostname. One headline could describe
    // neither, so somebody who had simply not chosen an address was sent to
    // look at a Shopify binding that was never the problem. The second
    // condition is `deployable_hostname_unchosen` now, so this can name its
    // own again.
    title: "A storefront has no store to talk to",
    next: "The binding lives in the manifest, beside the deployable it belongs to.",
  },
  deployable_store_unknown: {
    // THE OTHER SHAPE OF THE SAME SENTENCE, and the difference is where the
    // repair is. Above, the manifest says nothing; here it names a store this
    // run could not attach -- there is no such store, it is not yours to read,
    // or you may read it and not attach it. One code covers all three,
    // deliberately: separating them would answer what is on the cluster for
    // somebody outside the tier that decides who may look.
    //
    // IT IS A NOTE, NEVER A REFUSAL (Connect Shopify, D5), beside a run that
    // published. When NOTHING is bound yet the storefront is placed as a
    // draft with no store, which the engine will not take live until a store
    // is connected. When the deployable is already bound the store is
    // unchanged, because leaving a binding alone is not a privileged act and
    // an automatic deploy borrows a rankless writer that can read no store at
    // all. The title says what is true in both; the next line names the
    // repair, which is also the same in both.
    title: "This storefront's store was not attached",
    next: "Connect a store on the deployable's Store panel. The page can go live for design review; shopping needs a connected store. An existing binding is kept.",
  },
  deployable_hostname_unchosen: {
    // THE OTHER HALF, and a placement problem rather than a manifest one: the
    // app is fine, nobody has said where it should live. The repair is on the
    // Where-it-lives stop, which is where the rail sends it.
    //
    // A person meets this by redeploying a source that declares an app they
    // have never deployed -- so the second sentence names the other way out,
    // which is usually the one they want.
    title: "A declared app has no address yet",
    next: "Choose one at Where it lives, or leave the app out and deploy the rest.",
  },
  dsl_domain_reserved: {
    title: "This package ships MemQL under a name the engine owns",
    next: "",
  },
  dsl_automation_name_taken: {
    // An automation is found by its name alone across the cluster, so a name
    // belongs to one automation. The server's sentence names the automation
    // and what holds the name; this supplies the headline and that nothing
    // was deployed.
    title: "An automation in this package has a name that is already taken",
    next: "Nothing was deployed. Give the automation a name of its own, then deploy again.",
  },
  dsl_construct_name_taken: {
    // A construct is reached by its bare name wherever no namespace is
    // written, so a name the engine uses is the engine's, and one another
    // installed domain declares reaches neither. The server's sentence names
    // the construct and what holds the name.
    title: "A construct in this package has a name that is already taken",
    next: "Nothing was deployed. Give the construct a name of its own, or import the engine's with use, then deploy again.",
  },
  dsl_executor_taken: {
    // A gate belongs to the construct, not to the executor: the server's
    // sentence names the executor and the engine's builtin to call instead.
    title: "A builtin in this package binds an executor the engine's own builtin binds",
    next: "Nothing was deployed. Call the engine's builtin instead, then deploy again.",
  },
  dsl_domain_name_invalid: {
    title: "A MemQL directory in this package is not named like a domain",
    next: "Nothing was deployed. Rename the directory with lower-case letters, digits and underscores, then deploy again.",
  },
  dsl_refuses_boot: {
    title: "This package's MemQL would stop a node starting",
    next: "These are the same checks a node runs at boot, so nothing was deployed. Fix them in the source and deploy again.",
  },
  dsl_access_gate_foreign_deployable: {
    // A GATE THAT COULD ONLY EVER ANSWER 404 (design record 2026-10-29, D5).
    // The server's sentence names the construct, its file and the deployables
    // this package does declare, so it renders verbatim; this supplies the
    // headline and the one thing the sentence leaves to the reader, that
    // nothing was deployed.
    title: "A gate in this package names an app it does not declare",
    next: "Nothing was deployed. Name one of this package's own deployables in the gate, then deploy again.",
  },
  dsl_access_gate_foreign_domain: {
    // The same rule's other half: the deployable is fine, and the construct
    // reads or writes a concept of a domain this package does not ship. The
    // repair is a different line, which is why it is a different code.
    title: "A gate in this package is bound to MemQL it does not ship",
    next: "Nothing was deployed. Bind the gated construct to a concept of one of this package's own domains, then deploy again.",
  },
  source_too_large: {
    // The code covers the SOURCE and the BUILT OUTPUT, and COUNTS as well as
    // sizes: stages.go raises it for a built tree over the byte cap and for
    // one over the file-COUNT cap, and the build surface raises it for a
    // source too big to travel there at all. So the headline names neither
    // the object nor a byte size; the sentence names the limit that was hit
    // and, where there is one, the variable that raises it.
    title: "This is over the limits this cluster accepts",
    next: "",
  },
  source_unreadable: {
    // THE ENGINE'S CATCH-ALL, and this headline is the best of a bad set --
    // recorded here so the next reader knows it was examined rather than
    // overlooked. component/packages spells `source_unreadable` for roughly
    // two dozen conditions across seven files, and only about half are about
    // a source. The rest: "no package/site/deployment %q is readable by this
    // caller", "deployment %q belongs to a different package", "deployment %q
    // finished as %q rather than succeeded", "this cluster has no build
    // surface configured", "... no DSL staging surface ...", "... no rollout
    // surface ...".
    //
    // No single headline is true of all of those, and this build must supply
    // one: `SERVER_SENTENCE_ONLY` would be the honest home, and the coverage
    // gate in test/deployables/build.test.tsx requires COPY membership for
    // every engine code. So the headline stays with the reading the code is
    // DOCUMENTED for (refusal.go: "the fetched snapshot is not an archive
    // this engine can open at all"), which is also the reading the rail
    // commits to by parking this code on the Source stop. The durable repair
    // is engine-side: codes of their own for the conditions that are not
    // about a source.
    title: "This cluster could not read the source",
    next: "",
  },
  bundle_path_invalid: {
    // THE NEXT STEP, NOT A CAUSE. Five conditions share this code -- an entry
    // with an empty name, an absolute path, a NUL byte in the name, a path
    // escaping the package root, and a path this cluster will not read -- and
    // the line here used to assert the fourth for all five. The sentence
    // names the entry and what is wrong with it; the repair is the same
    // whichever it was.
    title: "This archive is not a plain tree",
    next: "Repack the tree as a plain directory and try again.",
  },
  go_pack_not_deployable: {
    title: "The Go pack was not deployed",
    next: "",
  },
  dsl_language_line_unread: {
    // A WARNING, NOT A REFUSAL (epic memql#5356): the package deploys. A
    // memql.toml at the root of dsl/ is read by no mount -- each domain
    // carries its own -- so boot ignores it. The server's sentence says where
    // the line belongs; this says the one thing it does not, that nothing was
    // held back because of it.
    title: "A memql.toml at the root of dsl/ is never read",
    next: "The deploy goes ahead: boot ignores this file.",
  },
  dsl_requires_authoring: {
    // Owner or developer, and admin deliberately NOT: admin is
    // user-management authority, developer is engineering authority, and
    // deploying a DSL domain is authoring constructs. Naming both roles
    // rather than "you may not" is what tells a reader whether to ask for a
    // role or ask somebody else to deploy. The server's sentence names the
    // domains, so it renders verbatim and this supplies only the headline.
    title: "Deploying MemQL needs the owner or developer role",
    next: "",
  },
  archive_confirmation_mismatch: {
    // TWO CONFIRMATIONS SHARE THIS CODE: archiving a deployable types its
    // address LABEL, archiving a source types the source's NAME. The
    // server's sentence quotes the exact string to type.
    title: "What you typed does not match",
    next: "",
  },
  deactivate_confirmation_mismatch: {
    // The APP'S NAME, never its hostname: the address is generated and is not
    // what a person calls the thing. The server's sentence quotes it.
    title: "That is not this app's name",
    next: "Type it exactly as it appears above. The check is the server's, so nothing was written.",
  },
  deployable_build_failed: {
    title: "The build did not finish",
    next: "Every site is still serving what it was serving. The build output is below.",
  },
  deployable_build_timeout: {
    title: "The build ran out of time",
    // The two repairs, in the order somebody should try them. Naming the
    // variable matters: without it the only apparent option is "make the
    // build faster", which is not always possible.
    next: "Every site is still serving what it was serving. Make the build faster, or ask an operator to raise MEMQL_PACKAGES_BUILD_TIMEOUT_SECONDS.",
  },
  no_workbench_peer: {
    title: "This cluster has no build surface running",
    // Nothing here is the author's to fix, and saying so is the useful half:
    // otherwise somebody spends an afternoon on a build script that is fine.
    next: "Nothing was built and nothing was published. This is a cluster problem rather than one with your source -- an operator needs to look at the workbench.",
  },
  no_worker_available: {
    // NOT "cannot build this". Of the three sentences behind this code, one
    // is that no machine matched, one is that this cluster could not READ the
    // machines you have paired, and one is that the route exists and cannot
    // yet ask you for the per-run approval a computer-use act needs. In two
    // of the three the machines are perfectly capable. What is true in all
    // three is that none of them took the build.
    title: "None of your machines took this build",
    next: "",
  },
  deployment_abandoned: {
    title: "This deploy stopped reporting progress",
    // Said plainly, because the natural reading of a stopped deploy is that
    // it broke -- and nothing says it did. Nothing says its node was lost either:
    // a silent heartbeat is all the sweep has, and it has written that about a
    // node that was fine.
    // "the same source" rather than "a fresh run", because that is what the
    // button next to this actually does: Retry deploys the bytes THIS run had
    // already fetched, so it deploys what this run was deploying rather than
    // whatever the branch has moved to since. The first draft said "a fresh
    // run" and contradicted its own control, which a browser caught by
    // putting the two side by side.
    // Not "nothing was published": a run lost at the roll or while publishing
    // may already have changed what is live. The row's own sentence, drawn just
    // above this, says what its stage can have changed.
    next: "Your source did not cause this, and nothing failed that this cluster can name. Retry runs it again from the same source it had already fetched.",
  },
  snapshot_unavailable: {
    title: "There is nothing stored to retry from",
    next: "",
  },
  build_request_invalid: {
    title: "This cluster could not read the build request",
    next: "",
  },
  build_source_unreadable: {
    title: "The build surface could not read the source",
    next: "",
  },
  build_output_missing: {
    title: "The build finished and produced no files",
    next: "",
  },
  build_output_too_large: {
    title: "The built output is over the size this cluster accepts",
    next: "",
  },
  build_forward_failed: {
    title: "The build surface stopped answering mid-build",
    next: "Nothing was published. Retry starts a fresh run.",
  },
  build_entry_refused: {
    title: "The build surface refused this request",
    next: "",
  },
  deployable_publish_failed: {
    title: "The site could not be published",
    next: "",
  },
  deploy_failed: {
    // The pipeline's own code for a fault that is not a refusal -- a store or
    // a storage call that failed mid-run. The server's sentence is the error
    // itself, and the honest next step is the one the append-only rule
    // prescribes everywhere else: a new attempt.
    title: "This deploy did not finish",
    next: "Nothing about the source was changed. Deploy again to start a fresh attempt.",
  },

  // -- the compose epic (memql#4885): personal source credentials and the
  //    target model. The engine half lands beside these; the copy is here
  //    first so the first refusal to reach a browser has a name. --

  credential_not_found: {
    title: "This source's credential is not one you can use",
    next: "Pick one of your own credentials on the Source stop, or add a new one there.",
  },
  credential_revoked: {
    title: "This source's credential was revoked",
    next: "Switch the source to another credential on its Source stop.",
  },
  source_host_unsupported: {
    title: "Only github.com today",
    next: "Paste a github.com URL, or upload the tree as a zip in Files.",
  },
  deployable_target_not_offered: {
    // The server's sentence names the kind ("iOS is not offered on this
    // cluster yet"); it is rendered on the What-it-is stop verbatim and the
    // rest of the package deploys, so there is no next step to give.
    title: "That kind is not offered on this cluster yet",
    next: "",
  },

  // -- the two PLACEMENT halves (memql#4887). Both say the deploy SUCCEEDED
  //    and one optional half of the address did not. The pipeline applies
  //    them after the publish, under the caller's own actor, and records the
  //    guard's refusal on the outcome rather than failing the run -- so a
  //    headline reading as a failed deploy would be the opposite of what
  //    happened, and would send somebody looking for a site that is already
  //    serving. The server's sentence, beneath, names the specific guard. --

  deployable_account_refused: {
    title: "It is live, but not tied to that client",
    next: "The deployable is serving at its address. Set the client on its Where it lives stop.",
  },
  deployable_domain_refused: {
    title: "It is live at its cluster address, but the domain was not bound",
    next: "The deployable is serving. Add the domain again on its Where it lives stop, where the two DNS records are.",
  },

  // -- the GitHub Connect epic (memql#4915): a credential that is an
  //    authorization GRANT rather than a pasted token. Each of these exists
  //    because the token vocabulary above answers the wrong question under a
  //    grant -- "private, or not there" is one 404 under a token and three
  //    distinct facts with three different repairs under a grant. The engine
  //    half lands in its own task; the copy is here first so the first
  //    refusal to reach a browser has a name. --

  reconnect_required: {
    // NOT an error tone anywhere it renders: nothing is broken and nothing
    // was lost. GitHub stopped honouring the grant -- the token expired, or
    // somebody revoked the authorization there -- and the repair is one
    // click with no typing.
    title: "Your GitHub connection needs renewing",
    next: "Reconnect GitHub in Settings > Sources. Nothing else changes.",
  },
  repository_not_installed: {
    // The grant is good and the person CAN see the repository; the app is
    // simply not installed on it. Saying "not found" here would send
    // somebody hunting for a permission problem that does not exist.
    title: "The app is not installed on that repository",
    next: "Install it on that repository at GitHub, then pick it again.",
  },
  installation_pending: {
    // The server's sentence NAMES THE ORGANISATION, and that name is the
    // whole useful content: the repair belongs to somebody else, and the
    // person's one next step is knowing whom to ask. A next step composed
    // here could only be a worse copy of it.
    title: "Waiting for an organization owner to approve",
    next: "",
  },
  github_app_not_configured: {
    // The CLUSTER's condition, not this person's. The sentence says what to do
    // instead AND who can change it -- a cluster owner, by that name, because
    // this used to say "ask an operator" to the one person reading it who was
    // the operator. Where they do it is the same place a connection is
    // renewed, so the two sentences name it the same way.
    title: "This cluster has no GitHub connection set up",
    next: "Paste a URL and a token instead. A cluster owner sets GitHub up in Settings > Sources.",
  },
  connect_state_invalid: {
    // A connect state is consumed exactly once, so this is the SECOND click
    // on a link as often as it is an expired one. Starting again costs
    // nothing, which is why the copy does not dwell on which it was.
    title: "That sign-in link is no longer valid",
    next: "Start again from Connect GitHub.",
  },

  // -- registering the cluster's GitHub App from here (engine design record
  //    2026-09-20-github-app-setup) --
  github_app_managed_by_environment: {
    // Not something anybody signed in here can change, owner included: the
    // environment outranks a stored registration wherever the app is read, so
    // one made from here would be written and then ignored.
    title: "This cluster's GitHub link is set by its deployment",
    next: "It is changed where the cluster is deployed, not here.",
  },
  github_app_setup_forbidden: {
    // Every person's connection is made against the app, which makes
    // registering or removing it the cluster's business rather than theirs.
    title: "Only a cluster owner can set up GitHub",
    next: "Ask a cluster owner, or paste a URL and a token instead.",
  },
  github_app_setup_invalid: {
    title: "That is not a GitHub organization",
    next: "Enter the organization's login: the name in its github.com address.",
  },
  github_app_setup_state_invalid: {
    // `connect_state_invalid`'s sibling, separate because the repair is: this
    // one starts the SETUP again, and pressing Connect would do nothing.
    title: "That setup link is no longer valid",
    next: "Start again from Set up GitHub.",
  },
  github_app_setup_failed: {
    // THE ONE FAULT OF THE FIVE. Nothing is half-kept on the cluster -- the
    // stored values are all six or none -- but GITHUB may have created the app
    // before the cluster failed to keep it, and app names are unique across
    // GitHub: a second attempt under the same name is refused there, on a page
    // that does not say why. So the next step names the leftover.
    title: "GitHub could not be set up",
    next: "Nothing was kept here. If GitHub now lists an app it made for this cluster, delete it there, then start again.",
  },

  // -- the end of Connect Shopify (engine design record
  //    2026-09-23-connect-shopify, 12.6); connect_state_invalid above too --
  exchange_failed: {
    // The provider did not trade the approval for a token. Nothing was
    // written, so trying again is safe. GitHub Connect answers it as well.
    title: "The connection was not completed",
    next: "Nothing was changed. Try connecting again.",
  },
  signature_invalid: {
    // Checked before the link is spent, so the Connect is still open. The
    // usual cause is a saved secret that is not this app's.
    title: "Shopify's reply could not be verified",
    next: "Check the app's client secret on the Store panel, save it again, then connect again.",
  },
  permission_lost: {
    // Judged when Shopify sent the person back, under their role then.
    title: "You can no longer connect this storefront",
    next: "Ask a cluster owner for access to this storefront's store.",
  },
  scopes_missing: {
    title: "Shopify granted less than the storefront needs",
    next: "Add the required Storefront scopes to the app in Shopify, release it, then connect again.",
  },
  storefront_token_failed: {
    // The store IS connected; only the Storefront token is missing.
    title: "Connected, but the Storefront token could not be made",
    next: "Press Connect Shopify again to retry, or paste a Storefront token.",
  },

  // -- Connect Shopify's four builtins, on the Store panel (engine design
  //    record 2026-09-23-connect-shopify, 12.1-12.5). Plain for now; the
  //    Store panel's own pass revisits the wording. --
  site_not_writable: {
    title: "You cannot change this storefront",
    next: "Ask its owner or a cluster owner for access.",
  },
  not_a_storefront: {
    title: "This deployable is not a Shopify storefront",
    next: "",
  },
  store_not_named: {
    // The shop comes from the run that published the storefront, never from
    // the browser, so deploying is the only way to name it.
    title: "This storefront does not name a Shopify store yet",
    next: "Name the store in the package manifest, deploy, then connect.",
  },
  store_redacted: {
    title: "This store's data was removed at Shopify's request",
    next: "A removed store cannot be connected again.",
  },
  app_credentials_invalid: {
    title: "The app's client ID and secret are needed",
    next: "Copy both from the app in Shopify's Dev Dashboard, then save again.",
  },
  secret_name_ambiguous: {
    // A fault in the cluster's own records, not in what was typed.
    title: "This store's saved credentials are duplicated",
    next: "Nothing was changed. Ask a cluster owner to remove the duplicate.",
  },
  store_not_connected: {
    title: "This store is not connected yet",
    next: "Connect Shopify first, then paste a Storefront token if you need one.",
  },
  storefront_token_required: {
    title: "A live storefront needs this store's Storefront token",
    next: "Paste a new token instead of clearing it.",
  },
  storefront_token_invalid: {
    title: "Shopify did not accept that Storefront token",
    next: "Nothing was kept. Check the token in Shopify and paste it again.",
  },
  shopify_app_not_saved: {
    title: "No Shopify app is saved for this store",
    next: "Save the app's client ID and secret on the Store panel, then connect.",
  },

  // -- the lifecycle's fourth rung, and the stop button (epic memql#4937) --

  site_not_deletable: {
    // NAMES THE NEXT STEP, because "archive it first" is the whole answer. A
    // refusal that only said no would leave somebody looking for a control
    // that is deliberately not there yet.
    //
    // The headline says ARCHIVED rather than "still serving": delete runs
    // from `archived` or `draft`, so this refusal also meets somebody who has
    // ALREADY unpublished -- and telling them the deployable is still serving
    // when they just paused it reads as a fault in the cluster. The next step
    // makes the unpublish conditional for the same reason.
    title: "This deployable has not been archived yet",
    next: "Archive it first -- take it offline if it is still live -- and delete becomes available. Deleting is the end of the line, so it only runs from a state nothing is served from.",
  },
  delete_confirmation_mismatch: {
    title: "That is not this deployable's name",
    next: "Type it exactly as it appears above. The check is the server's, so nothing was written.",
  },
  site_system_owned: {
    // The person did nothing wrong and cannot fix this, so the copy explains
    // the rule rather than suggesting a repair that does not exist.
    title: "This is one of the cluster's own surfaces",
    next: "MemQL OS is re-seeded at every boot and is exempt from the lifecycle -- there is nothing to change here.",
  },
  deployment_not_cancellable: {
    // Two situations, one code, and the server's sentence says which: a run
    // that already finished, or one past the roll. Both mean "there is
    // nothing left to stop", which is what the headline says.
    title: "There is nothing left to stop",
    // CONDITIONAL, because only one of the two arms is about the roll: a run
    // that already finished is not restarting anything, and explaining the
    // roll to somebody who stopped a finished run describes a thing that did
    // not happen. The server's sentence says which arm this is.
    next: "If it is past the roll, this cluster is restarting onto its staged MemQL and stopping half way through is worse than letting it finish -- it will close on its own.",
  },
  deployment_cancelled: {
    // NOT A FAULT, and the copy leads with that. `cancelled` is somebody's own
    // decision, and reporting it back to them as a failure is the exact thing
    // the separate terminal status exists to prevent.
    title: "You stopped this deploy",
    next: "Nothing was published, and every deployable is still serving what it was serving. Deploy again whenever you are ready.",
  },
  deployable_skipped: {
    // Also not a fault: it is the record of a choice, and the whole point of
    // recording it is that a reader can tell it from a step that went missing.
    title: "You left this one out",
    next: "Nothing was built for it, and anything it already serves is untouched. Deploy it on its own whenever you want it.",
  },

  // -- the capability gate (epic memql#5289, task memql#5305). NOT one of
  //    component/packages' codes: it is the engine's own, from
  //    component/memql/requires_capability.go, and the coverage gates read
  //    that file too. --

  capability_not_held: {
    // THE OS HIDES A CONTROL WHOSE PART THE PERSON DOES NOT HOLD, so this
    // only ever meets somebody through a stale shell, a grant revoked
    // mid-session or a deep link -- never a button they were offered. The
    // server's sentence names the construct and the part (`execute on
    // app:deployables/publish`); this says what a part is and who can hand
    // one out. Not a fault: nothing broke, and the next step is a person.
    title: "This needs a part of Deployables you have not been granted",
    next: "An owner or admin can grant it to you in Settings, under Access. Nothing was changed.",
  },

  // -- pipelines (epic memql#5477; where a step executes, epic memql#5478).
  //    Each lands on a PIPELINE RUN, one of its steps and its check run on
  //    GitHub -- never on a deploy, so none parks a stop on the deploy rail,
  //    and a source whose pipeline cannot compile still deploys (D9). The
  //    server's sentence names the stage, the step and the value; these say
  //    what kind of thing happened and where it is fixed. The sentences for
  //    where a step executes are the runner's own (epic memql#5478), adapted
  //    to this table's two halves. --

  // The manifest's pipeline: block, and the plan compiled from it. A run whose
  // block does not compile fails before any step runs.
  pipeline_not_declared: {
    title: "This repository declares no pipeline",
    next: "Add a pipeline: block to its memql-package.yaml.",
  },
  pipeline_stage_invalid: {
    // "Declares no stages" is one of this code's sentences, so the headline is
    // about the stages as a whole rather than one of them.
    title: "The pipeline's stages are not valid",
    next: "The message says which stage and why. Fix it in memql-package.yaml and push the change.",
  },
  pipeline_step_invalid: {
    title: "A step of this pipeline is not valid",
    next: "The message says which step and why. Fix it in memql-package.yaml and push the change.",
  },
  pipeline_select_invalid: {
    title: "The pipeline's select: block is not valid",
    next: "The message says which entry and why. Fix it in memql-package.yaml and push the change.",
  },
  pipeline_select_missing: {
    // Two sentences share this code: the manifest names no import graph, or
    // none was read for this run. The first is the one a person meets.
    title: "A step's Go packages could not be chosen",
    next: "The message says why. Most often the pipeline needs select: { go: import-graph } in memql-package.yaml.",
  },
  pipeline_event_unknown: {
    title: "A stage runs on an event this cluster does not know",
    next: "Use one of the events or modes the message lists.",
  },
  pipeline_bucket_unknown: {
    title: "A step names a bucket the pipeline does not declare",
    next: "Declare it under select.buckets, or correct the name in the step's when.bucket.",
  },
  pipeline_service_unknown: {
    title: "A step names a service the pipeline does not declare",
    next: "Declare it under services, or correct the name in the step.",
  },
  pipeline_need_unknown: {
    // The closed set is in the server's sentence and not restated here: a
    // list copied into this table is the copy that drifts.
    title: "A step names a need this cluster does not know",
    next: "Use one of the needs the message lists, or remove it from the step.",
  },
  pipeline_secret_invalid: {
    title: "A step's secret name is not one this cluster accepts",
    next: "Rename it as the message describes.",
  },
  pipeline_secret_not_allowed: {
    // A CONSENT, NOT A FAULT. The owner decides which secrets a pipeline may
    // read, and the step asked for one outside that list, so it did not run.
    title: "A step uses a secret the pipeline's owner has not allowed",
    next: "The owner can add it to the pipeline's allowed secrets, or remove it from the step.",
  },
  pipeline_fleet_not_consented: {
    // The same shape: a need sends a step to somebody's own machine, and the
    // owner has not let this pipeline use the fleet.
    title: "A step needs a fleet machine, and this pipeline runs on the cluster only",
    next: "The pipeline's owner can let it use the fleet, or remove the need from the step.",
  },

  // The trigger (D6): a fork's head is refused, never queued.
  pipeline_fork_refused: {
    title: "This cluster does not run pull requests from forks",
    next: "Push the branch to the repository itself to run it.",
  },

  // The run.
  pipeline_runner_unavailable: {
    // The cluster's condition, not the repository's, and the next line says so
    // before anybody goes looking for a mistake in a manifest that is fine.
    title: "This cluster has no pipeline runner yet",
    next: "Nothing ran, and the repository is not the cause. Ask an operator to set up a runner.",
  },
  pipeline_executor_error: {
    title: "The runner could not run this step",
    next: "Re-run the step. If it fails the same way, ask an operator to look at the runner.",
  },
  pipeline_execution_uncertain: {
    title: "The previous step’s outcome is unknown",
    next: "Check whether it completed before starting another attempt.",
  },
  pipeline_admission_closed: {
    // The node driving the run stopped starting new work (it could not confirm
    // another step's cleanup) while this step waited to be handed to a machine
    // or a Job.
    // The driver takes such an attempt back, so this is rarely read; when it
    // is, it must not send anybody looking for a fault in the step.
    title: "This step was not started",
    next: "Nothing ran. The run sends it again when it resumes, so there is nothing to do.",
  },
  pipeline_secret_missing: {
    title: "A secret this step uses has no value on this cluster",
    next: "The pipeline's owner can store a value under that name, then re-run the step.",
  },
  pipeline_disconnected: {
    // Somebody disconnected the pipeline while a run waited. A decision, not a
    // fault, and the headline does not say when because a resumed run meets it
    // part-way through.
    title: "This pipeline is disconnected",
    next: "The run did not go ahead. Connect the pipeline again, and the next push runs it.",
  },
  pipeline_branch_invalid: {
    // A mistyped branch is caught before GitHub is asked, so the answer
    // names the rule and the way to write it.
    title: "That is not a branch name GitHub accepts",
    next: "Use the name as GitHub shows it, such as main or feature/login.",
  },
  pipeline_already_connected: {
    // One pipeline per repository. A second would write a second check run
    // with the same name on every commit, so connect refuses it and names the
    // way forward rather than the rule.
    title: "This repository already has a pipeline",
    next: "Another source runs its checks. Disconnect that pipeline first, or work from that source.",
  },
  pipeline_nothing_to_rerun: {
    // Re-run failed on a run with nothing that failed: one that passed, or
    // one refused before any step ran.
    title: "This run has no failed step to run again",
    next: "Re-run it whole instead.",
  },
  pipeline_check_permission_missing: {
    // A NOTE: the run executes and concludes as usual. An app registered
    // before pipelines cannot write checks until its permissions are widened
    // on GitHub, so this run is missing only from GitHub's checks.
    title: "GitHub refused this run's check",
    next: "The run itself went ahead. Give the GitHub App permission to write checks on GitHub and accept it, so later runs report there.",
  },

  // Skips: a step the plan or the run chose not to execute. None is a fault.
  pipeline_stage_blocked: {
    title: "Skipped because an earlier stage failed",
    next: "It runs once the stages before it pass.",
  },
  pipeline_not_affected: {
    // The server's sentence says which: no change under the step's bucket, or
    // no affected Go packages.
    title: "Skipped because the change touched nothing this step covers",
    next: "Nothing to do. It runs when a change touches what it covers.",
  },
  pipeline_passed_earlier: {
    // Re-run failed (epic memql#5479): the attempt this one re-runs passed
    // the step with the same packages, so it is carried rather than run. Or a
    // run of the same commit passed it, or for a release, a run of the same
    // source tree. The server's sentence says which ("Passed in attempt 1.",
    // "Verified on the same source tree in run <id>.").
    title: "Not run again: it already passed",
    next: "",
  },

  // Where a step executes (epic memql#5478).
  pipeline_step_timeout: {
    title: "The step ran past its time limit and was stopped",
    next: "Raise the step's timeout in memql-package.yaml, or split the work. On one of your machines, its pipelines max_timeout_sec can be the limit.",
  },
  pipeline_run_ceiling: {
    title: "The run passed its wall-clock ceiling",
    next: "Its unfinished steps were stopped or never started. Shorten the run or run fewer steps at once, or ask an operator to raise MEMQL_PIPELINES_RUN_MAX_MINUTES.",
  },
  pipeline_no_machine_for_need: {
    title: "No online machine of yours offers what this step needs",
    next: "Turn on a machine that has it and allow pipelines in its policy, or drop the need.",
  },
  pipeline_fleet_disabled: {
    title: "Computer use is switched off for your machines",
    next: "Steps that need a machine cannot run. Switch it back on in Fleet.",
  },
  pipeline_isolation_unenforced: {
    // The runner checks the cluster before it starts anything, so a run that
    // meets this has no step started, and the repair is the cluster's.
    title: "This cluster does not enforce the network isolation pipeline steps need",
    next: "No step was started. Enable a network policy engine on the cluster (on AKS: az aks update --network-policy), then re-run.",
  },
  pipeline_job_rejected: {
    title: "The cluster refused to start the step",
    next: "The message says why; usually the namespace quota or an invalid image reference.",
  },
  pipeline_job_unschedulable: {
    title: "No cluster node had room to run the step",
    next: "Lower the step's demands or wait for capacity.",
  },
  pipeline_image_pull_failed: {
    title: "The step's image could not be pulled",
    next: "Check the image reference and that the registry allows anonymous pulls.",
  },
  pipeline_clone_failed: {
    title: "The repository could not be fetched at this commit",
    next: "Check that the GitHub App still has access and the commit exists.",
  },
  pipeline_service_failed: {
    title: "A service the step depends on did not start",
    next: "Open the full log; the service's own lines are at the end.",
  },
  pipeline_step_cancelled: {
    title: "The step was cancelled",
    next: "Re-run when ready.",
  },
  pipeline_step_disk_exceeded: {
    // The step's own doing, as a timeout is: what counts is its working copy,
    // its containers' own files and their logs; a declared cache does not.
    title: "The step wrote more to disk than a pipeline step may",
    next: "Write less, or declare a cache for what a tool keeps between runs. An operator can raise the overlay's ephemeral-storage limit.",
  },
  pipeline_step_memory_exceeded: {
    // The step's own doing, as its disk is: the kernel's out-of-memory killer
    // took a process of its command. Its exit code is kept beside the code.
    title: "The step ran out of memory",
    next: "Run fewer processes at once, or reserve more with the step's memoryMiB, up to the cluster's command limit.",
  },
  pipeline_node_lost: {
    title: "The node running the step went away before it finished",
    next: "Re-run the step.",
  },
  pipeline_artifact_too_large: {
    title: "An artifact was over the size limit and was not saved",
    next: "Narrow the artifact paths.",
  },
  pipeline_artifact_missing: {
    // A NOTE: the command's outcome stands. This also covers log archive
    // and Library storage failures, not only unmatched artifact paths.
    title: "A log or artifact was not saved",
    next: "Check the details below, resolve the problem, then re-run.",
  },
  pipeline_artifact_unavailable: {
    title: "The step's artifacts could not be verified and saved",
    next: "Open the step's failure details, resolve the collection or storage error, then re-run.",
  },
  pipeline_log_capped: {
    // A NOTE: nothing was lost, only the live view stopped.
    title: "The live log stopped at its line limit",
    next: "Open the full log, which is in the Library.",
  },

  // The notify stage (epic memql#5480): a run announced on a channel. Each
  // fails the notify step, and so the run. The server's sentence names the
  // channel, and for a delivery what the outbound worker said, masked.
  pipeline_channel_missing: {
    title: "The notify stage names a channel that does not exist",
    next: "Create the channel in Deployables > Settings > Channels, or correct its name in memql-package.yaml, then re-run.",
  },
  pipeline_channel_archived: {
    // A DECISION, NOT A FAULT: somebody archived the channel.
    title: "The channel this notify stage names is archived",
    next: "Name an active channel in memql-package.yaml, or set one up in Deployables > Settings > Channels, then re-run.",
  },
  pipeline_channel_not_allowed: {
    // A CONSENT, NOT A FAULT: a channel says which pipelines it accepts.
    title: "This channel does not accept deliveries from this pipeline",
    next: "Allow the pipeline on the channel in Deployables > Settings > Channels, then re-run.",
  },
  pipeline_channel_invalid: {
    // Two repairs in two places: the channel's own settings (a secret name, a
    // recipient), or the VALUE stored in the globalSecret it names, which must
    // be a Discord webhook URL. The server's sentence says which, and never
    // repeats a value.
    title: "The channel cannot deliver as it is set up",
    next: "The message says what is wrong. Correct the channel in Deployables > Settings > Channels; or, when the secret's value is not a Discord webhook URL, store the webhook's URL in that globalSecret. Then re-run.",
  },
  pipeline_notify_failed: {
    title: "The notification was not delivered",
    next: "The message says why. Check the channel's webhook or addresses and the cluster's outbound allowlist, then re-run.",
  },
  pipeline_sarif_delivery_failed: {
    title: "The security report could not be delivered",
    next: "Read the step's error and check the GitHub connection. Inspect the publication receipt before starting another scan.",
  },
  pipeline_sarif_undelivered: {
    title: "Security report delivery is unconfirmed",
    next: "Check the publication receipt and GitHub's ingestion status. A pending upload can finish later; an uncertain upload is not sent again automatically.",
  },
  pipeline_notify_undelivered: {
    // NOT "failed": the step stopped waiting, and its sentence says where the
    // delivery stood. One still being retried can arrive later.
    title: "The notification had not arrived when the step stopped waiting",
    next: "The message says where its delivery stood. One still being retried can arrive later; re-running sends another.",
  },
  pipeline_timings_unreadable: {
    // A NOTE: the step's outcome stands; only the timing table missed a sample.
    title: "The step's Go test timings could not be read from its log",
    next: "Nothing to do: its packages keep their earlier timings until a run measures them again.",
  },
  pipeline_outcome_trimmed: {
    // A NOTE: the record of the step was cut to fit, never its files.
    title: "Some file ids or timings were left out of the step's recorded result",
    next: "The files themselves are in the Library, filed under this run and step.",
  },
};

/**
 * Codes the engine emits for which the server's sentence IS the whole copy:
 * no headline this build could add would say more than the sentence does.
 *
 * Empty today, and kept so the coverage test (test/deployables/refusals.test.ts)
 * has a second acceptable home for a code: every code the engine can emit
 * must be in COPY or here, and a code in neither renders under the neutral
 * heading -- the designed fallback for a fault nobody anticipated, not a
 * place to leave a known one.
 *
 * NOTE the second gate. test/deployables/build.test.tsx runs its own coverage
 * assertion over `knownCodes()` ALONE, so a code moved here to say "the
 * sentence is the whole copy" fails that one. `source_unreadable` -- the
 * engine's catch-all, and the strongest candidate this table has -- is in
 * COPY for that reason, with the finding recorded on its entry.
 */
export const SERVER_SENTENCE_ONLY: readonly string[] = [];

/**
 * copyFor returns the headline and next step for a code, or null when this
 * cluster has said something this build does not have a name for.
 *
 * A null result is the signal to render the server's message ALONE, under a
 * neutral heading -- never under a guessed one.
 */
export function copyFor(code: string): RefusalCopy | null {
  return COPY[code.trim()] ?? null;
}

/** Every code this build renders copy for. Exported for the coverage test. */
export function knownCodes(): string[] {
  return Object.keys(COPY).sort();
}

/**
 * Codes that are somebody's NEXT STEP rather than a fault.
 *
 * `--os-warn`, NEVER `--os-error` (epic memql#4915's design plan states it
 * for the first two by name: "neither is a fault and both are somebody's
 * next step"). The other three are the same shape, and each one's own copy
 * above says so: the app is not installed on that repository yet, this
 * cluster never had a GitHub App, the link was already used. Nothing is
 * broken in any of them, and painting them in the fault colour teaches a
 * person to read the fault colour as decoration.
 *
 * It is a CLOSED list rather than a rule over the copy table, because "has a
 * next step" is true of half the package refusals and several of those --
 * MemQL that would stop a node booting -- are faults with a repair.
 */
const NOT_A_FAULT: ReadonlySet<string> = new Set([
  // A part not held is somebody's next step (ask for the grant), not a
  // fault: the shell hid the control, and the engine kept its promise.
  "capability_not_held",
  "reconnect_required",
  "installation_pending",
  "repository_not_installed",
  "repository_not_accessible",
  "source_connection_unavailable",
  "source_repository_mismatch",
  "github_app_not_configured",
  "connect_state_invalid",
  // Four of the setup flow's five. Whose app it is, who may register one, a
  // login that was mistyped and a link that was already used are each
  // somebody's next step; `github_app_setup_failed` is left out ON PURPOSE,
  // because a registration the cluster could not keep is a fault.
  "github_app_managed_by_environment",
  "github_app_setup_forbidden",
  "github_app_setup_invalid",
  "github_app_setup_state_invalid",
  // Connect Shopify's: a secret or scopes to fix in Shopify, access to ask for.
  "signature_invalid",
  "permission_lost",
  "scopes_missing",
  // And its builtins': each is a step to take -- access to ask for, a deploy,
  // an app to save, a token to fix. `secret_name_ambiguous` is left out ON
  // PURPOSE: duplicated credential rows are a fault in the cluster's records.
  "site_not_writable",
  "not_a_storefront",
  "store_not_named",
  "store_redacted",
  "app_credentials_invalid",
  "store_not_connected",
  "storefront_token_required",
  "storefront_token_invalid",
  "shopify_app_not_saved",
  // Pipelines'. Every SKIP and every NOTE, by class (component/pipelines/
  // refusal.go): a step not run because nothing it covers changed, because an
  // earlier stage failed or because an earlier attempt passed it; a check
  // GitHub refused, an artifact path that matched nothing, a live log at its
  // limit, timings that could not be read, a recorded result cut to fit.
  "pipeline_not_affected",
  "pipeline_stage_blocked",
  "pipeline_passed_earlier",
  "pipeline_check_permission_missing",
  "pipeline_artifact_missing",
  "pipeline_log_capped",
  "pipeline_timings_unreadable",
  "pipeline_outcome_trimmed",
  // And the ones whose cause is somebody's DECISION rather than a fault: a
  // fork's policy, a secret or the fleet the owner has not allowed, computer
  // use switched off, a pipeline disconnected, a step cancelled, a channel
  // archived or not accepting this pipeline. A manifest that does not
  // compile, anything that broke where a step executes, and a notification
  // that did not go, stay faults: each has a repair, and the repair is the
  // point.
  "pipeline_fork_refused",
  "pipeline_secret_not_allowed",
  "pipeline_fleet_not_consented",
  "pipeline_fleet_disabled",
  "pipeline_disconnected",
  "pipeline_already_connected",
  "pipeline_nothing_to_rerun",
  "pipeline_step_cancelled",
  "pipeline_channel_archived",
  "pipeline_channel_not_allowed",
]);

/**
 * The tone a refusal renders in.
 *
 * Read at the RENDER SITE rather than baked into `ProblemNotice`, because the
 * same component carries a build's own failures elsewhere in this app and
 * those are faults. An unknown code is an error: a fault nobody anticipated
 * is the one thing that must not be dressed as a next step.
 */
export function toneFor(code: string): "error" | "warn" {
  return NOT_A_FAULT.has(code.trim()) ? "warn" : "error";
}
