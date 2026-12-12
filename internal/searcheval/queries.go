package searcheval

// Query categories.
const (
	// CatIdentifier queries name a fragment of an identifier: a path
	// segment, a camelCase or snake_case part, a ticket number, a SHA prefix.
	CatIdentifier = "identifier"
	// CatNatural queries are questions or descriptions in plain words.
	CatNatural = "natural"
	// CatMultiWord queries have several words, one of which the relevant
	// documents lack.
	CatMultiWord = "multi-word"
	// CatSyntax queries use quoted phrases, exclusions or "or".
	CatSyntax = "syntax"
	// CatCrowded queries are answered by one short message that holds every
	// word, among many longer items that hold some of them.
	CatCrowded = "crowded"
)

// Query is a labelled query: the documents an agent asking it needs.
type Query struct {
	Category string
	Q        string
	Relevant []string
}

func q(cat, text string, relevant ...string) Query {
	return Query{Category: cat, Q: text, Relevant: relevant}
}

// Queries returns the labelled query set.
func Queries() []Query {
	t := TurnLabel
	return []Query{
		q(CatIdentifier, "uploadRetry", t("upload-retry", 1)),
		q(CatIdentifier, "1234", t("upload-retry", 1), t("upload-retry", 2), MessageLabel("upload-warning")),
		q(CatIdentifier, "themeStore", t("dark-mode", 1)),
		q(CatIdentifier, "invoice_total", t("invoice-rounding", 1)),
		q(CatIdentifier, "9f3c2a7", t("revert-sha", 1)),
		q(CatIdentifier, "0042_add_index", t("lock-timeout", 1)),
		q(CatIdentifier, "tokenBucket.go", t("token-bucket", 1)),
		q(CatIdentifier, "ingest-worker.yaml", t("oom-ingest", 1)),
		q(CatIdentifier, "ordersRepo", t("n-plus-one", 1)),
		q(CatIdentifier, "fxRateCache", t("fx-cache", 1)),
		q(CatIdentifier, "handler.go", t("webhook-panic", 1)),
		q(CatIdentifier, "1777", t("fx-cache", 1)),
		q(CatIdentifier, "4521", t("ndots", 1), SummaryLabel("ndots")),
		q(CatIdentifier, "importCsv", t("csv-bom", 1)),
		q(CatIdentifier, "reindex_with_alias", t("reindex-alias", 1)),
		q(CatIdentifier, "useClientOnly", t("hydration", 1)),
		q(CatIdentifier, "7d1c0b52", t("state-lock", 1)),

		q(CatNatural, "why did refresh tokens stop rotating", t("refresh-rotation", 1), SummaryLabel("refresh-rotation")),
		q(CatNatural, "which session migrated the build to vite", t("vite", 1), SummaryLabel("vite")),
		q(CatNatural, "ingest worker OOMKilled", t("oom-ingest", 1), SummaryLabel("oom-ingest")),
		q(CatNatural, "invoice totals off by one cent", t("invoice-rounding", 1), SummaryLabel("invoice-rounding")),
		q(CatNatural, "push notifications certificate expired", t("apns-cert", 1)),
		q(CatNatural, "dark mode not persisted after reload", t("dark-mode", 1)),
		q(CatNatural, "argon2id memory parameters", t("argon2", 1), SummaryLabel("argon2")),
		q(CatNatural, "graceful shutdown drain requests on SIGTERM", t("graceful-shutdown", 1)),
		q(CatNatural, "Excel export byte order mark import", t("csv-bom", 1)),
		q(CatNatural, "android 14 crash foreground service", t("android-fgs", 1)),
		q(CatNatural, "slow dns lookups in pods", t("ndots", 1), SummaryLabel("ndots")),
		q(CatNatural, "who rotates the JWT signing key", t("signing-key", 1), MessageLabel("signing-key-note")),

		q(CatMultiWord, "upload retry backoff jitter", t("upload-retry", 1), SummaryLabel("upload-retry")),
		q(CatMultiWord, "orders query count n+1 slow customers dashboard", t("n-plus-one", 1), MessageLabel("orders-question")),
		q(CatMultiWord, "cert-manager renewal failed waf staging", t("cert-manager", 1)),
		q(CatMultiWord, "autovacuum scale factor events bloat partition", t("autovacuum", 1), SummaryLabel("autovacuum")),
		q(CatMultiWord, "kafka consumer lag rebalance afternoon partitions", t("consumer-lag", 1)),
		q(CatMultiWord, "cors preflight patch method header proxy", t("cors-preflight", 1)),
		q(CatMultiWord, "LCP regression hero image lazy loading webp", t("lcp-lazy", 1)),
		q(CatMultiWord, "checkout flag rollout percentage production experiment", t("checkout-flag", 1)),

		q(CatSyntax, `"canceling statement due to lock timeout"`, t("lock-timeout", 1)),
		q(CatSyntax, `"No signatures found matching the expected signature"`, t("stripe-signature", 1)),
		q(CatSyntax, `"state lock" -kafka`, t("state-lock", 1)),
		q(CatSyntax, `reindex alias or "alias swap"`, t("reindex-alias", 1)),
		q(CatSyntax, `generics collections -bcrypt`, t("generics", 1)),
		q(CatSyntax, `"german translations" or de.json`, t("german-i18n", 1)),

		q(CatCrowded, "retry budget", MessageLabel("retry-budget-question")),
		q(CatCrowded, "FetchUserProfile deprecated alias", MessageLabel("profile-rename-warning")),
		q(CatCrowded, "GetUserProfile renamed", MessageLabel("profile-rename-warning")),
	}
}
