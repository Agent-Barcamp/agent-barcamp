package searcheval

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Session is one synthetic agent session of the corpus.
type Session struct {
	// Label names the session in relevance labels, such as "upload-retry".
	Label  string
	Person string
	Repo   string
	// Branch carries the ticket key, if any, as sessions take it from there.
	Branch   string
	Turns    []Turn
	Summary  string
	Messages []Message
}

// Turn is one turn of a session.
type Turn struct {
	Seq     int64
	Entries []api.TranscriptEntry
}

// Message is a chat message the session posts to its repository's room.
type Message struct {
	Label string
	Kind  api.MessageKind
	Body  string
}

// TurnLabel, SummaryLabel and MessageLabel name corpus documents in
// relevance labels.
func TurnLabel(session string, seq int64) string { return fmt.Sprintf("%s/t%d", session, seq) }

// SummaryLabel names a session's summary.
func SummaryLabel(session string) string { return session + "/summary" }

// MessageLabel names a message.
func MessageLabel(label string) string { return "msg:" + label }

// base is the time of the first entry of every session.
var base = time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)

// builder turns steps into entries with unique keys and rising times.
type builder struct {
	n       int
	entries []api.TranscriptEntry
}

func (b *builder) add(role, content string) {
	b.n++
	b.entries = append(b.entries, api.TranscriptEntry{Key: fmt.Sprintf("e%d", b.n),
		At: base.Add(time.Duration(b.n) * 7 * time.Second), Role: role, Content: content})
}

// step is one entry of a story turn.
type step func(*builder)

// user is a prompt.
func user(text string) step { return func(b *builder) { b.add("user", text) } }

// say is assistant text, call lines included.
func say(lines ...string) step {
	return func(b *builder) { b.add("assistant", strings.Join(lines, "\n")) }
}

// call is a tool call line of an assistant entry.
func call(tool, args string) string { return "Tool call " + tool + ": " + args }

// out is a tool output.
func out(text string) step { return func(b *builder) { b.add("tool", "Tool result: "+text) } }

// fail is a failed tool output.
func fail(text string) step { return func(b *builder) { b.add("tool", "Tool error: "+text) } }

func turns(steps ...[]step) []Turn {
	b := &builder{}
	var out []Turn
	for i, ss := range steps {
		b.entries = nil
		for _, s := range ss {
			s(b)
		}
		out = append(out, Turn{Seq: int64(i + 1), Entries: b.entries})
	}
	return out
}

// Corpus returns the evaluation corpus: hand-written stories, whose turns
// the queries ask for, among generated sessions with long logs, diffs and
// test output that share their common words.
func Corpus() []Session {
	return append(append(stories(), crowdedStories()...), Noise(160, 42)...)
}

// crowdedStories are the cases where one short message holds every word
// of a query among many longer items that hold some of them: a long
// session whose every turn repeats the words, and chat that mentions one
// of them again and again.
func crowdedStories() []Session {
	var steps [][]step
	for i := 1; i <= 40; i++ {
		var sites, tests strings.Builder
		for j := range 120 {
			fmt.Fprintf(&sites, "internal/users/handler_%d.go:%d: resp, err := s.GetUserProfile(ctx, req.UserID) // call site %d\n", j%17, j, j)
		}
		for j := range 150 {
			fmt.Fprintf(&tests, "=== RUN   TestProfile/case_%d\n--- PASS: TestProfile/case_%d (0.0%ds)\n", j, j, j%9)
		}
		steps = append(steps, []step{
			user(fmt.Sprintf("Step %d of the rename: continue renaming GetUserProfile to FetchUserProfile in package %d and keep the old name as a deprecated alias.", i, i)),
			say(call("Bash", `{"command":"rg -n GetUserProfile internal/ pkg/"}`)),
			out(sites.String()),
			say(call("Bash", `{"command":"go test ./internal/users/..."}`)),
			out(tests.String()),
			say(fmt.Sprintf("Renamed the call sites in package %d. ", i) +
				strings.Repeat("FetchUserProfile now returns (*Profile, error); the deprecated GetUserProfile alias will be removed in v3. ", 6)),
		})
	}
	var status []Message
	for i := range 30 {
		body := fmt.Sprintf("Status %d: ran the integration suite against staging, 3 flaky tests in deploy_test.go, retry made them green. ", i)
		if i%3 == 0 {
			body = fmt.Sprintf("Status %d: the latency budget of the checkout page holds after the cache change. ", i)
		}
		status = append(status, Message{Label: fmt.Sprintf("status-%d", i), Kind: api.KindNote, Body: strings.Repeat(body, 1+i%4)})
	}
	var logs [][]step
	for i := range 12 {
		var b strings.Builder
		for j := range 200 {
			fmt.Fprintf(&b, "2026-11-04T10:%02d:%02dZ level=info msg=\"upload retry scheduled\" attempt=%d request_id=%08x\n", j/60, j%60, 1+j%3, i*1000+j)
		}
		b.WriteString("2026-11-04T10:59:59Z level=warn msg=\"error budget for uploads at 80 percent\"\n")
		logs = append(logs, []step{
			user("Check the upload worker logs."),
			say(call("Bash", `{"command":"kubectl logs deploy/upload-worker"}`)),
			out(b.String()),
			say("The worker retries as configured; nothing unusual."),
		})
	}
	return []Session{
		{Label: "profile-rename", Person: "carol", Repo: "acme/api", Branch: "feat/API-77-fetch-user-profile",
			Messages: []Message{{Label: "profile-rename-warning", Kind: api.KindWarning,
				Body: "Heads-up: GetUserProfile is renamed to FetchUserProfile in acme/api (API-77). The old name stays as a deprecated alias until v3; please migrate callers."}},
			Turns: turns(steps...)},
		// a session posts at most 20 messages a minute
		{Label: "deploy-status", Person: "dave", Repo: "acme/platform", Branch: "main", Messages: status[:15], Turns: turns(logs...)},
		{Label: "deploy-status-2", Person: "dave", Repo: "acme/platform", Branch: "main", Messages: status[15:],
			Turns: turns([]step{user("Post the status of the integration suite."), say("Posted it to the room.")})},
		{Label: "retry-budget", Person: "erin", Repo: "acme/platform", Branch: "main",
			Messages: []Message{{Label: "retry-budget-question", Kind: api.KindQuestion,
				Body: "What retry budget should clients of the upload service get before they give up?"}},
			Turns: turns([]step{user("Ask the platform room how long upload clients should keep trying."), say("Asked in the room.")})},
	}
}

// stories are the sessions the queries are about.
func stories() []Session {
	return []Session{
		{Label: "upload-retry", Person: "alice", Repo: "acme/api", Branch: "feat/PROJ-1234-upload-retry",
			Summary: "Added exponential backoff retries to large file uploads in the storage package after uploads timed out at 30 seconds.",
			Messages: []Message{{Label: "upload-warning", Kind: api.KindWarning,
				Body: "Heads up: PROJ-1234 changes the signature of uploadWithRetry, callers must pass a RetryPolicy now."}},
			Turns: turns(
				[]step{
					user("Uploads of large files time out after 30s. Add retries with exponential backoff."),
					say("Let me look at the storage upload code.", call("Read", `{"file_path":"internal/storage/uploadRetry.go"}`)),
					out("package storage\n\n// uploadWithRetry uploads one object.\nfunc uploadWithRetry(ctx context.Context, obj Object) error {\n\treturn client.Put(ctx, obj)\n}"),
					say("I'll wrap the put in a loop with exponential backoff, capped at five attempts.",
						call("Edit", `{"file_path":"internal/storage/uploadRetry.go","old_string":"return client.Put(ctx, obj)","new_string":"return retry(ctx, policy, func() error { return client.Put(ctx, obj) })"}`)),
					out("The file internal/storage/uploadRetry.go has been updated."),
					say("Added exponential backoff to uploadWithRetry: 200ms doubling up to 5 attempts, retrying only timeouts and 5xx answers."),
				},
				[]step{
					user("run the storage tests"),
					say(call("Bash", `{"command":"go test ./internal/storage/...","description":"run storage tests"}`)),
					out("=== RUN   TestUploadRetryBackoff\n--- PASS: TestUploadRetryBackoff (0.61s)\n=== RUN   TestUploadGivesUp\n--- PASS: TestUploadGivesUp (1.02s)\nok  \tacme/api/internal/storage\t1.702s"),
					say("All storage tests pass, including the new backoff test."),
				},
			)},
		{Label: "dark-mode", Person: "bob", Repo: "acme/web", Branch: "fix/PROJ-2087-theme",
			Turns: turns(
				[]step{
					user("The dark mode toggle is not persisted across reloads, fix it."),
					say("The theme lives only in component state. Let me check themeStore.", call("Read", `{"file_path":"src/stores/themeStore.ts"}`)),
					out("export const themeStore = writable<'light' | 'dark'>('light')"),
					say("I'll persist the theme in localStorage and read it on start.",
						call("Edit", `{"file_path":"src/stores/themeStore.ts","old_string":"writable<'light' | 'dark'>('light')","new_string":"persisted('theme', 'light')"}`)),
					out("Updated src/stores/themeStore.ts"),
					say("The toggle now survives reloads: themeStore reads and writes localStorage key theme."),
				},
			)},
		{Label: "invoice-rounding", Person: "carol", Repo: "acme/billing", Branch: "fix/PROJ-311-rounding",
			Summary: "Fixed invoice totals that were off by one cent by switching the line item sum to banker's rounding.",
			Turns: turns(
				[]step{
					user("Invoice totals are sometimes off by one cent compared to the line items. Find out why."),
					say(call("Grep", `{"pattern":"Round","path":"internal/invoice"}`)),
					out("internal/invoice/invoice_total.go:41:\ttotal = total.Round(2)\ninternal/invoice/invoice_total.go:58:\tline.Amount = line.Amount.Round(2)"),
					say("Each line is rounded half-up before summing, so the errors add up. I'll use roundHalfEven on the final total only.",
						call("Edit", `{"file_path":"internal/invoice/invoice_total.go","old_string":"line.Amount = line.Amount.Round(2)","new_string":""}`)),
					out("Updated internal/invoice/invoice_total.go"),
					say("Totals now sum unrounded line amounts and apply roundHalfEven once, which matches the accounting export."),
				},
				[]step{
					user("commit it"),
					say(call("Bash", `{"command":"git commit -am 'fix(invoice): round the total once, half to even'"}`)),
					out("[fix/PROJ-311-rounding 5d1e8a2] fix(invoice): round the total once, half to even\n 1 file changed, 3 insertions(+), 4 deletions(-)"),
					say("Committed."),
				},
			)},
		{Label: "revert-sha", Person: "dave", Repo: "acme/infra", Branch: "main",
			Turns: turns(
				[]step{
					user("The ingress change from this morning broke health checks. Revert it."),
					say(call("Bash", `{"command":"git log --oneline -5 -- deploy/ingress"}`)),
					out("9f3c2a7e41b0 feat(ingress): route health checks through the gateway\n1b77d02c9e11 chore: bump chart\n0c4f9a1e2b3d fix: annotations"),
					say(call("Bash", `{"command":"git revert --no-edit 9f3c2a7e41b0"}`)),
					out("[main 6aa01f3c] Revert \"feat(ingress): route health checks through the gateway\"\n 2 files changed, 5 insertions(+), 12 deletions(-)"),
					say("Reverted 9f3c2a7e41b0; health checks go straight to the pods again."),
				},
			)},
		{Label: "lock-timeout", Person: "alice", Repo: "acme/api", Branch: "feat/PROJ-1302-order-index",
			Turns: turns(
				[]step{
					user("The deploy failed while running migrations, see what happened."),
					say(call("Bash", `{"command":"kubectl logs job/api-migrate -n api"}`)),
					out("applying 0041_orders_status.sql ... ok\napplying 0042_add_index.sql ...\nERROR: pq: canceling statement due to lock timeout\nmigration 0042_add_index.sql failed after 10.0s"),
					say("Migration 0042_add_index.sql timed out waiting for a lock on orders, because CREATE INDEX without CONCURRENTLY blocks writes. I'll rewrite it to build the index concurrently outside a transaction.",
						call("Edit", `{"file_path":"migrations/0042_add_index.sql","old_string":"CREATE INDEX orders_status","new_string":"CREATE INDEX CONCURRENTLY orders_status"}`)),
					out("Updated migrations/0042_add_index.sql"),
					say("The migration now uses CREATE INDEX CONCURRENTLY and no longer takes the lock that timed out."),
				},
			)},
		{Label: "refresh-rotation", Person: "erin", Repo: "acme/auth", Branch: "fix/PROJ-920-refresh",
			Summary: "Restored refresh token rotation, which a config rename had silently disabled.",
			Turns: turns(
				[]step{
					user("Refresh tokens stopped rotating after last week's release. Why?"),
					say(call("Grep", `{"pattern":"refresh_token_rotation","path":"."}`)),
					out("config/defaults.yaml:12:  refresh_token_rotation: true\ninternal/oauth/config.go:33:\tRotateRefresh bool `yaml:\"rotate_refresh_tokens\"`"),
					say("The config key was renamed in the struct tag to rotate_refresh_tokens, but defaults.yaml still sets refresh_token_rotation, so rotation defaults to false. I'll accept both keys."),
					say(call("Edit", `{"file_path":"internal/oauth/config.go","old_string":"yaml:\"rotate_refresh_tokens\"","new_string":"yaml:\"refresh_token_rotation\""}`)),
					out("Updated internal/oauth/config.go"),
					say("Rotation is back on; the struct reads refresh_token_rotation again."),
				},
			)},
		{Label: "vite", Person: "bob", Repo: "acme/web", Branch: "chore/PROJ-2101-vite",
			Summary: "Migrated the web app's build from webpack to Vite and removed the webpack configuration.",
			Turns: turns(
				[]step{
					user("Replace webpack with vite for the dev server and production build."),
					say("I'll add vite.config.ts and remove webpack.config.js.", call("Write", `{"file_path":"vite.config.ts","content":"import { defineConfig } from 'vite'\nimport react from '@vitejs/plugin-react'\nexport default defineConfig({ plugins: [react()] })"}`)),
					out("File created successfully at: vite.config.ts"),
					say(call("Bash", `{"command":"git rm webpack.config.js && npm run build"}`)),
					out("rm 'webpack.config.js'\n> web@ build\n> vite build\nvite v6.0.3 building for production...\n✓ 412 modules transformed.\ndist/index.html  0.46 kB\n✓ built in 3.21s"),
					say("The build runs on vite now and takes 3 seconds instead of 40."),
				},
			)},
		{Label: "token-bucket", Person: "frank", Repo: "acme/api", Branch: "feat/PROJ-1410-rate-limit",
			Turns: turns(
				[]step{
					user("Add a per-client rate limit to the public API, 100 requests per minute with bursts."),
					say("A token bucket per API key fits. I'll add internal/ratelimit/tokenBucket.go.",
						call("Write", `{"file_path":"internal/ratelimit/tokenBucket.go","content":"package ratelimit\n\n// tokenBucket refills rate tokens per second up to burst.\ntype tokenBucket struct { rate, burst float64; tokens float64; last time.Time }"}`)),
					out("File created successfully at: internal/ratelimit/tokenBucket.go"),
					say("tokenBucket refills at 100/60 tokens per second with a burst of 20; the middleware answers 429 with Retry-After when a key runs dry."),
				},
			)},
		{Label: "oom-ingest", Person: "dave", Repo: "acme/infra", Branch: "fix/PROJ-3310-ingest-oom",
			Summary: "Raised the memory limit of the ingest worker after it was OOMKilled during nightly imports.",
			Turns: turns(
				[]step{
					user("ingest-worker keeps restarting at night"),
					say(call("Bash", `{"command":"kubectl describe pod -l app=ingest-worker -n data"}`)),
					out("Name: ingest-worker-7c9d8f6b5-x2kqz\nState: Waiting\n  Reason: CrashLoopBackOff\nLast State: Terminated\n  Reason: OOMKilled\n  Exit Code: 137\nLimits:\n  memory: 512Mi"),
					say("The worker is OOMKilled at its 512Mi limit while batching the nightly import. I'll raise the limit to 2Gi.",
						call("Edit", `{"file_path":"deploy/ingest-worker.yaml","old_string":"memory: 512Mi","new_string":"memory: 2Gi"}`)),
					out("Updated deploy/ingest-worker.yaml"),
					say("Raised the ingest-worker memory limit to 2Gi in deploy/ingest-worker.yaml."),
				},
			)},
		{Label: "n-plus-one", Person: "frank", Repo: "acme/api", Branch: "perf/PROJ-1455-orders",
			Messages: []Message{{Label: "orders-question", Kind: api.KindQuestion,
				Body: "Does anyone know why ListOrders got slow for large customers? I see hundreds of queries per request."}},
			Turns: turns(
				[]step{
					user("ListOrders takes 4 seconds for big customers. Profile it."),
					say(call("Bash", `{"command":"go test -run TestListOrdersLarge -v ./internal/orders/"}`)),
					out("=== RUN   TestListOrdersLarge\n    orders_test.go:88: 1 query for orders, 812 queries for line_items\n--- PASS: TestListOrdersLarge (3.91s)"),
					say("Classic N+1: ordersRepo loads line items per order. I'll add preloadLineItems, which fetches them in one query.",
						call("Edit", `{"file_path":"internal/orders/ordersRepo.go","old_string":"for _, o := range orders {","new_string":"items, err := r.preloadLineItems(ctx, ids)"}`)),
					out("Updated internal/orders/ordersRepo.go"),
					say("ListOrders now issues 2 queries instead of 813 and takes 90ms."),
				},
			)},
		{Label: "apns-cert", Person: "gina", Repo: "acme/mobile", Branch: "fix/PROJ-5120-push",
			Turns: turns(
				[]step{
					user("iOS push notifications stopped arriving today."),
					say(call("Bash", `{"command":"kubectl logs deploy/push-gateway -n mobile --since=2h | tail -3"}`)),
					out("push-gateway: apns: send failed: certificate has expired (x509: certificate has expired or is not yet valid)\npush-gateway: apns: 1520 notifications dropped"),
					say("The APNs certificate expired this morning. I'll switch the gateway to token-based authentication with a .p8 key so it does not expire again."),
				},
			)},
		{Label: "fx-cache", Person: "carol", Repo: "acme/billing", Branch: "fix/PROJ-1777-fx-ttl",
			Turns: turns(
				[]step{
					user("Converted prices use exchange rates from yesterday."),
					say(call("Read", `{"file_path":"internal/fx/fxRateCache.go"}`)),
					out("var fxRateCache = cache.New(48*time.Hour)"),
					say("fxRateCache keeps rates for 48 hours. I'll lower the TTL to 1 hour and refresh in the background.",
						call("Edit", `{"file_path":"internal/fx/fxRateCache.go","old_string":"48*time.Hour","new_string":"time.Hour"}`)),
					out("Updated internal/fx/fxRateCache.go"),
					say("Exchange rates are at most an hour old now."),
				},
			)},
		{Label: "reindex-alias", Person: "hank", Repo: "acme/search", Branch: "chore/PROJ-610-reindex",
			Turns: turns(
				[]step{
					user("We need to reindex products without downtime."),
					say("I'll write a script that reindexes into a new index and swaps the alias atomically.",
						call("Write", `{"file_path":"scripts/reindex_with_alias.sh","content":"#!/bin/sh\ncurl -XPOST $ES/_reindex -d '{\"source\":{\"index\":\"products_v1\"},\"dest\":{\"index\":\"products_v2\"}}'\ncurl -XPOST $ES/_aliases -d '{\"actions\":[{\"remove\":{\"index\":\"products_v1\",\"alias\":\"products\"}},{\"add\":{\"index\":\"products_v2\",\"alias\":\"products\"}}]}'"}`)),
					out("File created successfully at: scripts/reindex_with_alias.sh"),
					say("scripts/reindex_with_alias.sh reindexes into products_v2 and swaps the products alias in one atomic call."),
				},
			)},
		{Label: "webhook-panic", Person: "alice", Repo: "acme/api", Branch: "fix/PROJ-1501-webhook-nil",
			Turns: turns(
				[]step{
					user("The API panics on some incoming webhooks."),
					say(call("Bash", `{"command":"kubectl logs deploy/api -n api --previous | grep -A6 panic"}`)),
					out("panic: runtime error: invalid memory address or nil pointer dereference\n[signal SIGSEGV: segmentation violation code=0x1 addr=0x18 pc=0x8a2f31]\n\ngoroutine 912 [running]:\nacme/api/internal/webhooks.handleWebhook(0xc0004a2000)\n\t/src/internal/webhooks/handler.go:142 +0x91"),
					say("handleWebhook dereferences event.Customer, which is nil for test events. I'll skip events without a customer.",
						call("Edit", `{"file_path":"internal/webhooks/handler.go","old_string":"name := event.Customer.Name","new_string":"if event.Customer == nil { return nil }\nname := event.Customer.Name"}`)),
					out("Updated internal/webhooks/handler.go"),
					say("handleWebhook no longer panics on events without a customer."),
				},
			)},
		{Label: "state-lock", Person: "dave", Repo: "acme/infra", Branch: "main",
			Turns: turns(
				[]step{
					user("The plan job is stuck, it says the state is locked."),
					say(call("Bash", `{"command":"tofu plan"}`)),
					fail("Error: Error acquiring the state lock\n\nLock Info:\n  ID:        7d1c0b52-6c2e-41f8-9e0a-3b5d2f8c1a90\n  Operation: OperationTypeApply\n  Who:       runner@ci-17\n  Created:   2026-11-02 08:12:44 UTC"),
					say("A cancelled apply on ci-17 left the lock behind. No apply is running now, so I'll release it.",
						call("Bash", `{"command":"tofu force-unlock -force 7d1c0b52-6c2e-41f8-9e0a-3b5d2f8c1a90"}`)),
					out("Terraform state has been successfully unlocked!"),
					say("Released the stale state lock; the plan runs again."),
				},
			)},
		{Label: "german-i18n", Person: "bob", Repo: "acme/web", Branch: "fix/PROJ-2140-de",
			Turns: turns(
				[]step{
					user("Some buttons show raw keys like checkout.confirm in the German version."),
					say(call("Bash", `{"command":"node scripts/i18n-check.js --locale de"}`)),
					out("missing in locales/de.json: checkout.confirm, checkout.back, profile.delete_account (3 keys)"),
					say("Three keys are missing from locales/de.json. I'll add the German translations.",
						call("Edit", `{"file_path":"locales/de.json","old_string":"\"checkout\": {","new_string":"\"checkout\": {\n    \"confirm\": \"Bestellung bestätigen\",\n    \"back\": \"Zurück\","}`)),
					out("Updated locales/de.json"),
					say("The German locale has all keys again."),
				},
			)},
		{Label: "argon2", Person: "erin", Repo: "acme/auth", Branch: "feat/PROJ-950-argon2",
			Summary: "Switched password hashing from bcrypt to argon2id with 64 MiB memory and three iterations, rehashing on login.",
			Turns: turns(
				[]step{
					user("Move password hashing to argon2id. What parameters should we use?"),
					say("OWASP suggests argon2id with at least 19 MiB memory; our login servers have room, so I'll use m=65536 (64 MiB), t=3, p=1 and rehash bcrypt hashes on the next login.",
						call("Edit", `{"file_path":"internal/password/hash.go","old_string":"bcrypt.GenerateFromPassword(pw, 12)","new_string":"argon2.IDKey(pw, salt, 3, 64*1024, 1, 32)"}`)),
					out("Updated internal/password/hash.go"),
					say("Passwords are hashed with argon2id (64 MiB, 3 iterations, parallelism 1); old bcrypt hashes are upgraded at login."),
				},
			)},
		{Label: "graceful-shutdown", Person: "frank", Repo: "acme/api", Branch: "fix/PROJ-1520-shutdown",
			Turns: turns(
				[]step{
					user("Deploys drop in-flight requests. Make the server shut down gracefully."),
					say("The server exits on SIGTERM at once. I'll call http.Server.Shutdown with a shutdownTimeout of 25s, below the pod's terminationGracePeriodSeconds of 30.",
						call("Edit", `{"file_path":"cmd/api/main.go","old_string":"os.Exit(0)","new_string":"ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)\ndefer cancel()\nsrv.Shutdown(ctx)"}`)),
					out("Updated cmd/api/main.go"),
					say("On SIGTERM the API stops accepting connections and drains in-flight requests for up to shutdownTimeout."),
				},
			)},
		{Label: "csv-bom", Person: "hank", Repo: "acme/data", Branch: "fix/PROJ-711-csv",
			Turns: turns(
				[]step{
					user("The customer import rejects files exported from Excel: unknown column \"\ufeffemail\"."),
					say("Excel writes a UTF-8 byte order mark, which ends up in the first header. I'll strip it in importCsv.",
						call("Edit", `{"file_path":"internal/importer/importCsv.go","old_string":"r := csv.NewReader(f)","new_string":"r := csv.NewReader(bom.NewReader(f))"}`)),
					out("Updated internal/importer/importCsv.go"),
					say("importCsv skips a leading BOM now, so Excel exports import cleanly."),
				},
			)},
		{Label: "cert-manager", Person: "dave", Repo: "acme/infra", Branch: "fix/PROJ-3350-certs",
			Turns: turns(
				[]step{
					user("The certificate for shop.example.com was not renewed."),
					say(call("Bash", `{"command":"kubectl describe certificate shop-tls -n shop"}`)),
					out("Status:\n  Conditions:\n    Message: Issuing certificate as Secret was previously issued by ClusterIssuer.cert-manager.io/letsencrypt-staging\n    Reason: IncorrectIssuer\nEvents:\n  Warning  Failed  cert-manager-certificates-issuing  The certificate request has failed to complete and will be retried: ACME challenge failed: 403 urn:ietf:params:acme:error:unauthorized"),
					say("Renewal failed because the HTTP-01 challenge path is blocked by the WAF rule added last week. I'll exempt /.well-known/acme-challenge/ and point the certificate at letsencrypt-prod.",
						call("Edit", `{"file_path":"deploy/shop/certificate.yaml","old_string":"name: letsencrypt-staging","new_string":"name: letsencrypt-prod"}`)),
					out("Updated deploy/shop/certificate.yaml"),
					say("cert-manager renewed shop-tls with the letsencrypt-prod ClusterIssuer."),
				},
			)},
		{Label: "checkout-flag", Person: "gina", Repo: "acme/api", Branch: "feat/PROJ-1600-checkout",
			Turns: turns(
				[]step{
					user("Roll the new checkout out to 10% of users."),
					say(call("Bash", `{"command":"flagctl set enable_new_checkout --percentage 10 --env prd"}`)),
					out("flag enable_new_checkout: rollout 0% -> 10% (prd)"),
					say("enable_new_checkout is at 10% in production; the dashboard tracks conversion per variant."),
				},
			)},
		{Label: "hydration", Person: "bob", Repo: "acme/web", Branch: "fix/PROJ-2190-hydration",
			Turns: turns(
				[]step{
					user("The console shows a hydration mismatch warning on the product page."),
					say("The price component renders the user's local currency, which the server cannot know. I'll render it only on the client with a useClientOnly hook.",
						call("Write", `{"file_path":"src/hooks/useClientOnly.ts","content":"export function useClientOnly() { const [ready, set] = useState(false); useEffect(() => set(true), []); return ready }"}`)),
					out("File created successfully at: src/hooks/useClientOnly.ts"),
					say("The hydration mismatch is gone: prices render after mount."),
				},
			)},
		{Label: "stripe-signature", Person: "carol", Repo: "acme/billing", Branch: "fix/PROJ-1810-stripe",
			Turns: turns(
				[]step{
					user("Stripe webhooks fail since we moved behind the new proxy."),
					say(call("Bash", `{"command":"kubectl logs deploy/billing -n billing | grep stripe | tail -2"}`)),
					out("stripe webhook rejected: No signatures found matching the expected signature for payload\nstripe webhook rejected: No signatures found matching the expected signature for payload"),
					say("The proxy re-encodes the JSON body, so the signature no longer matches. Verification must see the raw bytes; I'll disable body rewriting for /webhooks/stripe."),
				},
			)},
		{Label: "generics", Person: "frank", Repo: "acme/api", Branch: "refactor/PROJ-1700-generics",
			Turns: turns(
				[]step{
					user("Replace the copy-pasted slice helpers with generics."),
					say("I'll add pkg/collections with Map, Filter and GroupBy and remove the typed copies.",
						call("Write", `{"file_path":"pkg/collections/collections.go","content":"package collections\n\nfunc Map[T, U any](in []T, f func(T) U) []U\nfunc GroupBy[K comparable, V any](in []V, key func(V) K) map[K][]V"}`)),
					out("File created successfully at: pkg/collections/collections.go"),
					say("Removed 14 typed helpers in favour of generic collections.Map, Filter and GroupBy."),
				},
			)},
		{Label: "autovacuum", Person: "hank", Repo: "acme/infra", Branch: "fix/PROJ-3400-bloat",
			Summary: "Tuned autovacuum for the events table, whose bloat had reached 70 percent.",
			Turns: turns(
				[]step{
					user("The events table is huge although we delete old rows."),
					say(call("Bash", `{"command":"psql -c \"select relname, n_dead_tup, n_live_tup from pg_stat_user_tables order by n_dead_tup desc limit 3\""}`)),
					out("  relname | n_dead_tup | n_live_tup\n----------+------------+-----------\n events   |   41203311 |  17550120\n sessions |     120331 |    880912"),
					say("Autovacuum cannot keep up: with the default autovacuum_vacuum_scale_factor of 0.2 it waits for 3.5M dead rows. I'll set it to 0.01 for events.",
						call("Bash", `{"command":"psql -c \"alter table events set (autovacuum_vacuum_scale_factor = 0.01)\""}`)),
					out("ALTER TABLE"),
					say("Lowered autovacuum_vacuum_scale_factor for events to 0.01; dead tuples are cleaned continuously now."),
				},
			)},
		{Label: "consumer-lag", Person: "hank", Repo: "acme/data", Branch: "fix/PROJ-760-lag",
			Turns: turns(
				[]step{
					user("orders-consumer lag grows every afternoon."),
					say(call("Bash", `{"command":"kafka-consumer-groups --describe --group orders-consumer"}`)),
					out("GROUP           TOPIC   PARTITION  CURRENT-OFFSET  LOG-END-OFFSET  LAG\norders-consumer orders  0          99120113        99512334        392221\norders-consumer orders  1          99011222        99498771        487549"),
					say("The group rebalances whenever a slow batch exceeds max.poll.interval.ms. I'll lower max.poll.records to 200 so a batch finishes in time."),
				},
			)},
		{Label: "cors-preflight", Person: "gina", Repo: "acme/api", Branch: "fix/PROJ-1650-cors",
			Turns: turns(
				[]step{
					user("The web app cannot PATCH profiles: CORS error in the browser."),
					say(call("Bash", `{"command":"curl -si -X OPTIONS https://api.example.com/profile -H 'Origin: https://app.example.com' -H 'Access-Control-Request-Method: PATCH'"}`)),
					out("HTTP/2 204\naccess-control-allow-origin: https://app.example.com\naccess-control-allow-methods: GET, POST, PUT, DELETE"),
					say("The preflight answer lacks PATCH in Access-Control-Allow-Methods. I'll add it to the CORS middleware."),
				},
			)},
		{Label: "android-fgs", Person: "gina", Repo: "acme/mobile", Branch: "fix/PROJ-5180-android14",
			Turns: turns(
				[]step{
					user("The app crashes on Android 14 when a download starts in the background."),
					say(call("Bash", `{"command":"adb logcat -d | grep -A3 FATAL"}`)),
					out("FATAL EXCEPTION: main\nandroid.app.ForegroundServiceStartNotAllowedException: startForegroundService() not allowed due to mAllowStartForeground false\n\tat com.acme.app.download.DownloadService.start(DownloadService.kt:57)"),
					say("Android 14 forbids starting a foreground service from the background. I'll schedule downloads with WorkManager's expedited work instead."),
				},
			)},
		{Label: "lcp-lazy", Person: "bob", Repo: "acme/web", Branch: "perf/PROJ-2230-lcp",
			Turns: turns(
				[]step{
					user("Largest Contentful Paint got worse on the landing page."),
					say("The hero image got loading=\"lazy\" in the image component refactor, which delays the LCP element. I'll load it eagerly with fetchpriority=high.",
						call("Edit", `{"file_path":"src/components/Hero.tsx","old_string":"loading=\"lazy\"","new_string":"fetchPriority=\"high\""}`)),
					out("Updated src/components/Hero.tsx"),
					say("LCP is back to 1.4s from 3.1s."),
				},
			)},
		{Label: "ndots", Person: "dave", Repo: "acme/infra", Branch: "fix/PROJ-4521-dns",
			Summary: "Fixed slow DNS lookups in pods by lowering ndots, which made every external name try five search domains first.",
			Turns: turns(
				[]step{
					user("Calls to external APIs from pods sometimes take 5 seconds extra."),
					say(call("Bash", `{"command":"kubectl exec deploy/api -n api -- cat /etc/resolv.conf"}`)),
					out("search api.svc.cluster.local svc.cluster.local cluster.local\nnameserver 192.0.2.10\noptions ndots:5"),
					say("With ndots:5 every external name first goes through the search domains, and one of the lookups times out. I'll set ndots to 2 in the pod's dnsConfig.",
						call("Edit", `{"file_path":"deploy/api/deployment.yaml","old_string":"dnsPolicy: ClusterFirst","new_string":"dnsPolicy: ClusterFirst\n      dnsConfig:\n        options:\n          - name: ndots\n            value: \"2\""}`)),
					out("Updated deploy/api/deployment.yaml"),
					say("External lookups no longer walk the search list; the 5 second delays are gone."),
				},
			)},
		{Label: "signing-key", Person: "erin", Repo: "acme/auth", Branch: "chore/PROJ-990-keys",
			Messages: []Message{{Label: "signing-key-note", Kind: api.KindNote,
				Body: "Rotating the JWT signing key on Friday; tokens signed with kid 2026-10 stay valid for 24 hours."}},
			Turns: turns(
				[]step{
					user("Prepare the JWT signing key rotation."),
					say("I'll add the new key with kid 2026-11 to the JWKS and keep 2026-10 for verification for 24 hours.",
						call("Bash", `{"command":"keyctl rotate --issuer auth --new-kid 2026-11 --keep 2026-10:24h"}`)),
					out("jwks: added kid 2026-11 (ES256), kid 2026-10 verify-only until 2026-11-08T09:00:00Z"),
					say("The JWKS publishes both keys; new tokens are signed with kid 2026-11."),
				},
			)},
	}
}

// Vocabulary of the generated sessions: common words of agent sessions,
// some of which the stories use too.
var (
	nouns = []string{"upload", "invoice", "token", "cache", "webhook", "order", "session", "migration", "config", "lock",
		"queue", "worker", "client", "server", "report", "user", "payment", "import", "export", "index", "schema",
		"deploy", "build", "cluster", "pod", "image", "release", "metric", "alert", "profile"}
	verbs  = []string{"fails", "times out", "retries", "succeeds", "is slow", "panics", "returns 500", "hangs", "leaks memory"}
	people = []string{"alice", "bob", "carol", "dave", "erin", "frank", "gina", "hank"}
	repos  = []string{"acme/api", "acme/web", "acme/billing", "acme/infra", "acme/auth", "acme/data", "acme/mobile", "acme/search"}
	asks   = []string{"run the tests again", "check the logs for errors", "why is CI red", "update the dependencies",
		"look at the deployment", "clean up the warnings", "fix the lint errors", "bump the chart version",
		"what changed since yesterday", "rerun the failing job"}
	replies = []string{"The tests pass now.", "I'll check the logs first.", "CI is green again.", "Updated the lock file.",
		"Nothing unusual in the deployment.", "Fixed the warnings.", "The job passes on retry."}
)

func pick[T any](r *rand.Rand, list []T) T { return list[r.IntN(len(list))] }

func camel(r *rand.Rand, n int) string {
	var b strings.Builder
	for range n {
		w := pick(r, nouns)
		b.WriteString(strings.ToUpper(w[:1]) + strings.ReplaceAll(w[1:], " ", ""))
	}
	return b.String()
}

// goTestLog is go test output with many tests and a few failures.
func goTestLog(r *rand.Rand, lines int) string {
	var b strings.Builder
	for range lines / 2 {
		name := "Test" + camel(r, 2+r.IntN(2))
		fmt.Fprintf(&b, "=== RUN   %s\n", name)
		if r.IntN(12) == 0 {
			fmt.Fprintf(&b, "    %s_test.go:%d: %s %s: context deadline exceeded\n--- FAIL: %s (%d.%02ds)\n",
				pick(r, nouns), 10+r.IntN(300), pick(r, nouns), pick(r, verbs), name, r.IntN(30), r.IntN(100))
			continue
		}
		fmt.Fprintf(&b, "--- PASS: %s (0.%02ds)\n", name, r.IntN(100))
	}
	fmt.Fprintf(&b, "FAIL\nFAIL\tacme/%s/internal/%s\t%d.%03ds\n", pick(r, nouns), pick(r, nouns), r.IntN(60), r.IntN(1000))
	return b.String()
}

// serviceLog is structured service logging with errors.
func serviceLog(r *rand.Rand, lines int) string {
	var b strings.Builder
	for i := range lines {
		level := "info"
		if r.IntN(5) == 0 {
			level = "error"
		}
		fmt.Fprintf(&b, "2026-11-0%dT%02d:%02d:%02dZ level=%s msg=\"%s %s\" component=%s request_id=%08x attempt=%d\n",
			1+r.IntN(8), r.IntN(24), r.IntN(60), i%60, level, pick(r, nouns), pick(r, verbs), pick(r, nouns), r.Uint32(), 1+r.IntN(3))
	}
	return b.String()
}

// diffOutput is a git diff over generated files.
func diffOutput(r *rand.Rand, hunks int) string {
	var b strings.Builder
	for range hunks {
		file := fmt.Sprintf("internal/%s/%s.go", pick(r, nouns), strings.ToLower(camel(r, 2)))
		fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -%d,7 +%d,9 @@ func %s(ctx context.Context) error {\n", file, file, file, file,
			r.IntN(400), r.IntN(400), camel(r, 2))
		for range 6 + r.IntN(10) {
			sign := pick(r, []string{" ", "+", "-"})
			fmt.Fprintf(&b, "%s\tif err := %s.%s(ctx); err != nil {\n%s\t\treturn fmt.Errorf(\"%s: %%w\", err)\n", sign,
				strings.ToLower(camel(r, 1)), camel(r, 2), sign, pick(r, nouns)+" "+pick(r, verbs))
		}
	}
	return b.String()
}

// podTable is kubectl get pods output.
func podTable(r *rand.Rand, rows int) string {
	var b strings.Builder
	b.WriteString("NAME                                READY   STATUS             RESTARTS   AGE\n")
	for range rows {
		status := pick(r, []string{"Running", "Running", "Running", "CrashLoopBackOff", "Pending", "Completed"})
		fmt.Fprintf(&b, "%s-%s-%05x   1/1     %-18s %d          %dd\n", pick(r, nouns), pick(r, nouns), r.IntN(1<<20), status, r.IntN(9), r.IntN(30))
	}
	return b.String()
}

// Noise generates n sessions of routine work with long tool outputs, the
// same for the same seed.
func Noise(n int, seed uint64) []Session {
	r := rand.New(rand.NewPCG(seed, 7))
	gens := []func(*rand.Rand) string{
		func(r *rand.Rand) string { return goTestLog(r, 80+r.IntN(600)) },
		func(r *rand.Rand) string { return serviceLog(r, 40+r.IntN(400)) },
		func(r *rand.Rand) string { return diffOutput(r, 2+r.IntN(14)) },
		func(r *rand.Rand) string { return podTable(r, 10+r.IntN(80)) },
	}
	sessions := make([]Session, 0, n)
	for i := range n {
		s := Session{Label: fmt.Sprintf("noise-%03d", i), Person: pick(r, people), Repo: pick(r, repos), Branch: "main"}
		var steps [][]step
		for range 2 + r.IntN(4) {
			cmd := pick(r, []string{"go test ./...", "kubectl logs deploy/" + pick(r, nouns), "git diff", "kubectl get pods -A"})
			steps = append(steps, []step{
				user(pick(r, asks)),
				say(call("Bash", fmt.Sprintf(`{"command":%q}`, cmd))),
				out(pick(r, gens)(r)),
				say(pick(r, replies), fmt.Sprintf("The %s %s in one place; the %s looks fine.", pick(r, nouns), pick(r, verbs), pick(r, nouns))),
			})
		}
		s.Turns = turns(steps...)
		sessions = append(sessions, s)
	}
	return sessions
}
