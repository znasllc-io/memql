package app

// integrationsCore materializes every integration plug-in that has
// self-registered via memql.RegisterPlugin. The set of registrations is
// controlled by the blank imports in app/plugins_core.go (always-on) and
// build-tag-gated anchor files alongside it.
//
// Integrations with dependencies that don't fit the PluginContext surface
// (cognition, agent, stt) are still wired explicitly in the corresponding
// build-tagged app/integrations_*.go files.
func (a *App) integrationsCore() {
	a.materializePlugins()
	a.wireEmailPackageDefaults()
	// The Shopify connector's boot work -- seeding the first store from the
	// environment and reconciling every store's webhook subscriptions --
	// runs after registration and in the background. See
	// app/integrations_shopify.go for why it cannot be in the factory.
	a.registerShopifyConnector()
	a.registerKnowledgeSeedMaintenance()
	// The deploy pipeline's build surface, after materialization because it
	// joins two plug-ins that each register themselves (epic memql#4900).
	a.wirePackageBuildSurface()
	a.wirePackageGitHubApp()
	// Pipelines borrow that same GitHub App client and grant path, so they
	// are wired after it (epic memql#5477).
	a.wirePipelines()
	a.wireRepositoryAuthority()
	// agent() and the produceArtifact tool open a work goal rather than
	// minting a Plan (memql#5048). Both plug-ins are core, so this is core
	// too -- produceArtifact is called from an Assistant's tool loop, which
	// runs on a bff.
	a.wireAgentWorkGoals()
	// Procedure learning's Gate 1 (epic memql#5408, gap G7): the plug-in is
	// core, so its compile gate is installed on every node type too.
	a.wireProcedureIntegration()
	// What mails the owner of an API key that stops working. Installed on
	// every node type; the pass that calls it is placed by its automation.
	a.wireVendorKeyNotices()
	// What mails the calls capacity notices to the named primary owner. Installed
	// on every node type; the passes that call it are placed by their automations.
	a.wireCapacityNotices()
	// What mails the account notices (a client account's owner replaced or
	// handed on, somebody placed in it) and words them for a preview.
	// Installed on every node type; the pass that calls it is placed by its
	// automation.
	a.wireAccountNotices()
	a.Logger.Info("core integration providers registered")
}
