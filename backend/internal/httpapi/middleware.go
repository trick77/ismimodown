package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/trick77/ismimodown/internal/ban"
	"github.com/trick77/ship/kit/httpx"
	"github.com/trick77/ship/kit/ratelimit"
	"github.com/trick77/toolkit/analytics"
)

// contentSecurityPolicy is the page's resource allow-list.
//
// The site loads almost nothing from anywhere else: the SPA, its fonts and its
// icons are all embedded in the binary and served same-origin, and every fetch
// goes to this origin's /api. So the policy is 'self' throughout.
//
// The one exception is the Trakk collector (ANALYTICS_URL), and only when it
// is configured: its browser script comes from there and posts back there, so
// its origin is named on script-src and connect-src and nowhere else. Never by
// widening default-src: every other directive below is set explicitly, so a
// fallback wildcard would be one nobody reads. Microsoft Clarity was the
// exception before it; it went with ui/src/clarity.ts.
//
// 'unsafe-inline' for styles is the one concession, and it is unavoidable:
// ECharts positions its tooltip by writing inline style on a div it creates,
// and Tailwind's runtime does the same for CSS custom properties. Scripts get
// no such exception, which is the half that matters — there is no HTML sink in
// this UI (React escapes everything, no dangerouslySetInnerHTML anywhere), so
// script-src 'self' means an injected string has nowhere to execute.
//
// frame-ancestors 'none' rather than X-Frame-Options alone: modern browsers
// prefer it, and the header is kept alongside for the ones that do not.
// form-action and base-uri are 'none' because this page has no form and no
// <base> — declaring that costs nothing and closes two redirection tricks.
//
// analyticsOrigin is config.AnalyticsOrigin: validated there to be a bare origin,
// so it cannot end a directive.
func contentSecurityPolicy(analyticsOrigin string) string {
	self := "'self'"
	if analyticsOrigin != "" {
		self += " " + analyticsOrigin
	}
	return "default-src 'self'; " +
		"script-src " + self + "; " +
		"style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data:; " +
		"font-src 'self'; " +
		"connect-src " + self + "; " +
		"object-src 'none'; " +
		"base-uri 'none'; " +
		"form-action 'none'; " +
		"frame-ancestors 'none'"
}

// securityHeaders sets the response headers that bound what a browser will do
// with this site: kit's set (CSP, nosniff, X-Frame-Options DENY,
// Referrer-Policy same-origin, COOP, Permissions-Policy) plus the per-path
// Cross-Origin-Resource-Policy kit does not carry.
//
// It lives in the handler rather than in the Traefik labels so it travels with
// the binary: `make dev` and any future deployment get the same policy as
// production, and a reverse-proxy config change cannot silently drop it.
//
// HSTS is deliberately NOT set here. The process serves plain HTTP and does not
// know whether it is behind TLS; a Strict-Transport-Security header emitted on
// an http:// origin is ignored at best, and would be wrong on a local dev
// server. It belongs on the TLS terminator — see DEPLOY.md.
//
// Set before the handler runs, not after: headers must be in the map before
// anything writes a status, and the SSE stream writes its own immediately.
func securityHeaders(analyticsOrigin string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler { return securityHeadersFor(analyticsOrigin, next) }
}

func securityHeadersFor(analyticsOrigin string, next http.Handler) http.Handler {
	kit := httpx.SecurityHeadersWith(httpx.SecurityOptions{
		CSP:  contentSecurityPolicy(analyticsOrigin),
		COOP: "same-origin",
		// Nothing here needs a camera, a microphone or a location, and saying
		// so stops any future embedded content from asking on the site's behalf.
		PermissionsPolicy: "camera=(), microphone=(), geolocation=(), interest-cohort=()",
	})(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// No cross-origin caller has any business reading these responses, and
		// none needs to: the SPA is same-origin. Deliberately no
		// Access-Control-Allow-Origin anywhere — the API is public to read in a
		// browser tab, not to embed in someone else's page.
		h.Set("Cross-Origin-Resource-Policy", corpFor(r.URL.Path))
		kit.ServeHTTP(w, r)
	})
}

// clientKey is the caller's identity everywhere a caller is counted: the
// limiters' buckets, the ban store, the stream cap and the access log. Kit's
// ClientKey with one trusted hop: behind Traefik, RemoteAddr is the proxy and
// the LAST X-Forwarded-For entry is the one it appended (the first is
// caller-supplied and free to invent); an IPv6 caller is its /64, since
// rotating the low 64 bits is free and a per-address key bounds nobody.
var clientKey = ratelimit.ClientKey(1)

// isProbePath reports whether p is one of kit's health probes. The container
// healthcheck is never throttled, banned or logged: it cannot 404 or reach an
// exploit path, so it could only ever be collateral from another caller sharing
// its key — and a probe that fails because someone else scanned the box
// restarts a healthy container.
func isProbePath(p string) bool {
	return slices.Contains(probePaths, p)
}

// probePaths is kit's list, read once: isProbePath runs on every request.
var probePaths = httpx.DefaultProbePaths()

// ogCardPath is the link-preview card, and the ONE response on this site meant
// to be loaded by another origin.
const ogCardPath = "/og.png"

// corpFor picks the Cross-Origin-Resource-Policy for a path.
//
// same-origin everywhere except the og card. CORP is what a browser consults
// before letting one origin's page load another origin's subresource, so
// same-origin on /og.png tells every browser to refuse the picture that exists
// for exactly that purpose: the card named by og:image and twitter:image in
// index.html, drawn by ui/scripts/gen-og.sh, cache-busted with ?v= precisely so
// other people's clients re-fetch it.
//
// It is not the whole story, which is why this went unnoticed. The big preview
// surfaces — Slack, Discord, X, WhatsApp, Telegram, iMessage — fetch the image
// server-side and re-host or proxy it, and a server-side fetch does not consult
// CORP at all. What breaks is a client that hotlinks the URL into a page: some
// Mastodon and RSS web clients, and any site embedding the card in an <img>.
//
// cross-origin rather than dropping the header: the card is a public picture
// with nothing in it that is not already on the page, and an explicit value
// says that on purpose rather than leaving a default to be inferred. Everything
// else — the HTML, the API, the icons, the manifest — stays same-origin, since
// none of it has any business being embedded elsewhere.
func corpFor(p string) string {
	if p == ogCardPath {
		return "cross-origin"
	}
	return "same-origin"
}

// notFoundPenalty throttles a caller by the 404s it causes rather than by the
// requests it makes.
//
// The request limiter guards /api/* only, and rightly so: the SPA and its
// hashed assets are served from memory, and one page load is a dozen of them at
// once. But that leaves the entire non-API surface unmetered, and that is
// exactly where a scanner works — /wp-login.php, /.env, /.git/config, a
// wordlist of them, none of which the request limiter ever sees. Every one is a
// 404, and a caller producing nothing but 404s is not reading the page.
//
// Gate and charge are deliberately separate. EVERY request is checked against
// the caller's budget, including a static one — a scanner cut off from
// /wp-login.php must not still be free to pull the shell a thousand times — but
// only a 404 SPENDS from it. A visitor's page load therefore costs nothing and
// can never be throttled here, while a wordlist runs the bucket into debt
// within a handful of paths and stays there while it keeps spraying.
//
// Only 404 charges, not 4xx at large. A 429 from the request limiter and a 400
// from a bad window parameter are both things a real client produces; charging
// for those would compound the two limiters into something far harsher than
// either was sized for.
//
// What is exempt is in isUncounted404 below, with the reasoning for each: image
// misses, /.well-known, and every extensionless path. Taken together those are
// the 404s that software makes without a person asking it to — /favicon.ico on
// a first visit, Chrome's /.well-known probes, a crawler recrawling a URL the
// old soft 404 taught it existed — and none of them were ever charged, because
// until web.Handler stopped serving the shell for them they were not 404s at
// all.
//
// So what this limiter actually meters is a 404 with a non-image extension:
// .php, .env, .bak, .sql, .aspx. That is the shape of most of a wordlist, it is
// exactly what was metered before the soft 404 went away, and it is nothing a
// browser asks for on its own.
//
// A nil limiter disables it, so tests and callers that want no such limit need
// wire nothing.
func notFoundPenalty(l *ratelimit.Limiter, next http.Handler) http.Handler {
	if l == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isProbePath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		key := clientKey(r)
		if !l.Permitted(key) {
			// Knocking while blocked costs a token too, and this is the only
			// path that can put a caller into debt at all: the gate needs a
			// whole token to let a request through, so a charge levied after
			// the response can never take the bucket below zero. Without this
			// the block would be one refill long however long the spraying went
			// on, and the floor, the debt and this header would all be
			// describing a state nothing could reach.
			//
			// It cannot lock anyone out: the debt stops at -burst, so the worst
			// case is one bounded block, and a client that backs off at all
			// gains more from the refill than it loses by asking.
			l.Charge(key, 1)
			writeTooManyRequests(w, r, l.RetryAfter(key))
			return
		}
		// kit's status writer flushes through, so the /api/events SSE handler
		// keeps streaming behind it.
		rec := httpx.NewStatusWriter(w)
		next.ServeHTTP(rec, r)
		if rec.Status() == http.StatusNotFound && !isUncounted404(r.URL.Path) {
			l.Charge(key, 1)
		}
	})
}

// uncountedAssetExts are image extensions whose 404s are never charged.
//
// A browser asks for these on its own, against paths the page never named:
// /favicon.ico on every first visit (the page ships /icon.svg and no .ico),
// /apple-touch-icon.png and its -precomposed twin from iOS, and whatever icon a
// stale shell still references across a deploy. Several of those misses land
// before the visitor has clicked anything, so the budget was paying for the
// browser's guesses rather than for the caller's.
//
// Exempting them is cheap against a scanner rather than free: a wordlist is
// .php, .env, .bak and extensionless paths, so the moment it guesses anything
// but an image it spends from the same bucket as before. A caller that probes
// ONLY image paths is never charged and so never gated — a deliberate trade,
// since that is a narrow wordlist and banGate still answers the exploit names
// in it. The gate above is otherwise untouched: a caller already in debt gets a
// 429 for an icon like anything else, only the charge is waived.
var uncountedAssetExts = map[string]bool{
	".ico": true,
	".png": true,
	".svg": true,
}

// isUncountedAsset reports whether a 404 for this path should be free.
//
// Lowercased because the extension is the whole test and /FAVICON.ICO is the
// same request; path.Ext takes the last dot segment, so /x.png/y is correctly
// not an asset.
func isUncountedAsset(p string) bool {
	return uncountedAssetExts[strings.ToLower(path.Ext(p))]
}

// isUncounted404 reports whether a 404 for this path should be free at all:
// an icon by extension, anything under /.well-known, or any EXTENSIONLESS path.
//
// The /.well-known half is the same carve-out isDotPath already makes in
// exploitpaths.go, for the same reason — it is the one dotted prefix a browser
// or an operator has a real reason to ask for, and this binary serves nothing
// under it, so every such request is a miss made by software the visitor did
// not instruct. Charging for those puts a visitor's own browser into a budget
// sized for wrong guesses.
//
// The extensionless half exists because those paths did not 404 at all until
// web.Handler stopped serving the shell for them, so they have NEVER been
// charged. Keeping them free is therefore not a concession — it holds this
// limiter exactly where it has always been while the status code moves. What
// the status code change breaks if they are charged: a search engine holding
// any extensionless URL indexed from the soft-404 era recrawls it after a
// deploy, six of those inside ~2.5 minutes exhausts the burst, and the gate
// then 429s that caller on EVERYTHING — /, /robots.txt, /sitemap.xml — which
// is precisely the crawler lockout the soft-404 fix set out to prevent.
//
// What it costs: an extensionless wordlist walk is unmetered. That is the
// status quo rather than a new hole, and banGate still answers the exploit
// names in such a list with a 403 on the first request, before the mux.
//
// Reuses normalisePath so /.WELL-KNOWN/ and /.well-known/../.well-known/x are
// the same request here as they are to the ban gate. Anything with an
// extension that is not an image — .php, .env, .bak, .sql — is charged exactly
// as before, which is the shape most of a wordlist has.
func isUncounted404(p string) bool {
	if isUncountedAsset(p) {
		return true
	}
	if path.Ext(p) == "" {
		return true
	}
	clean := normalisePath(p)
	return clean == wellKnown || strings.HasPrefix(clean, wellKnown+"/")
}

// banGate blocks callers that have asked for something only an exploit scan
// asks for, and keeps blocking them for the store's TTL.
//
// This sits beside notFoundPenalty rather than inside it because the two answer
// different questions. The penalty meters volume: a caller gets a budget of
// wrong guesses because an honest browser makes some, and it refills, because
// an honest browser deserves to be forgiven. There is no such budget for
// /wp-admin/install.php — one is already the whole evidence — so metering it is
// the wrong instrument.
//
// It matches the path on the way IN, before the mux, rather than deriving the
// trigger from the response status the way notFoundPenalty does. That used to
// be load-bearing in the strongest sense — web.Handler answered any
// extensionless unknown path with index.html and a 200, so /phpmyadmin,
// /wp-admin and /actuator never produced a 404 to react to. It no longer is:
// those all 404 today. Matching the path is still the right instrument, because
// a 403 on the first wordlist entry costs the scanner its whole visit, where
// waiting for the 404 budget to drain lets it walk five more paths first.
//
// The response is a bare 403, not the 429 the limiter writes. A 429 with
// Retry-After is a negotiation — it tells the caller the request was legitimate
// but early, and names the moment to repeat it. Neither half is true here, and
// naming the moment publishes the ban's length to the one party with a use for
// it.
//
// A nil store disables it, matching notFoundPenalty, so tests wire nothing.
func banGate(store *ban.Store, next http.Handler) http.Handler {
	if store == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isProbePath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		// The same key the limiters and the request log use, so a ban, a 429
		// and a log line all name the caller identically.
		key := clientKey(r)

		exploit := isExploitPath(r.URL.Path)

		if store.Banned(key) {
			// A banned caller that goes back to scanning has its block reset to
			// a FULL term from this moment — not topped up, not left to run
			// out. So getting back in means actually stopping for 48 hours.
			//
			// Only a repeat EXPLOIT path renews it, though, and that
			// restriction is load-bearing. Renewing on any request at all reads
			// as the stricter choice and is in fact a trap: a key is an
			// address, an address can be a NAT or a CGNAT pool, and one device
			// behind it asking for /wp-login.php bans every other. If any of
			// those bystanders has the dashboard open, its own reconnect loop
			// and 5-minute refetch (see the stream effect in ui/src/App.tsx)
			// push the expiry out forever — the ban becomes permanent, the
			// documented "wait 48 hours" escape becomes unreachable, and the
			// victim has no way to know that a restart is the only way back.
			// A scanner, meanwhile, keeps walking its wordlist, so it renews
			// its own ban without help.
			if exploit {
				_, shouldLog := store.Ban(key)
				if shouldLog {
					logBan(clientIP(r), key, r.URL.Path, "extended", store)
				}
			}
			w.WriteHeader(http.StatusForbidden)
			return
		}

		if exploit {
			_, shouldLog := store.Ban(key)
			if shouldLog {
				logBan(clientIP(r), key, r.URL.Path, "new", store)
			}
			w.WriteHeader(http.StatusForbidden)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// logBan writes the one line someone reads when they want to know who is
// blocked, why, and until when.
//
// The triggering path is on it because this is also the line the operator reads
// after locking themselves out, and "banned" alone would not say which request
// did it. The expiry is absolute rather than a duration, so a line found in
// yesterday's logs still answers "is that caller still out?".
//
// Rate-limited by the store, not here: see ban.Store.Ban. The request logger
// records every 403 regardless, so nothing is lost when a line is suppressed —
// only the repetition, which is why the throttle can afford to be coarse.
func logBan(ip, key, path, kind string, store *ban.Store) {
	attrs := []any{
		"ip", ip,
		"ip_key", key,
		"path", path,
		"ban", kind,
	}
	if expires, ok := store.Expires(key); ok {
		attrs = append(attrs, "until", expires.UTC().Format(time.RFC3339))
	}
	slog.Warn("banned caller for exploit path", attrs...)
}

// writeTooManyRequests answers a throttled caller in the content type its path
// implies: a client that parses every /api/* response as JSON must not be
// handed text/plain, and a browser asking for a page gains nothing from JSON.
//
// Retry-After is this caller's own wait, taken from the limiter rather than
// written here as a constant: someone who has just run out is told one refill,
// someone who kept knocking is told the length of the debt it dug. A constant
// would be obeyed and answered with another 429.
func writeTooManyRequests(w http.ResponseWriter, r *http.Request, retryAfter time.Duration) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		httpx.TooManyRequests(w, retryAfter)
		return
	}
	httpx.SetRetryAfter(w, retryAfter)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write([]byte("too many requests\n"))
}

// accessLog is kit's access log with this site's caller address and key.
//
// Probes are skipped (kit's default): the healthcheck hits /readyz every 60s
// and would otherwise be most of the log volume on an idle server. Kit logs
// r.URL.Path and never the query string. It does log the User-Agent, which is
// caller-supplied text: the log is operator-only, and the agent is what tells a
// crawler from a scanner in it. Each response carries the line's request id in
// X-Request-Id.
//
// The caller is on the line twice:
//
//   - ip is the address (clientIP). It becomes ECS client.ip, which a collector
//     takes only as a single address, never as a /64.
//   - ip_key is clientKey, the limiters' OWN bucket key. Rotating an IPv6
//     address's low 64 bits is free, so over v6 the /64 is the identity that
//     means anything. A 429 line and the bucket that produced it name the same
//     thing, which is the only question a burst of 429s raises: one scraper, or
//     many readers.
//
// Routine lines at INFO rather than kit's DEBUG: this is every request, so the
// log is a visitor record for a public page, and how long it is kept is a
// deployment decision rather than this file's.
//
// A feed, when there is one, gets every logged request.
func accessLog(feed analytics.Feed) func(http.Handler) http.Handler {
	o := httpx.AccessLogOptions{
		ClientIP:     clientIP,
		RoutineLevel: slog.LevelInfo,
		Attrs: func(r *http.Request, _ int) []slog.Attr {
			return []slog.Attr{slog.String("ip_key", clientKey(r))}
		},
	}
	if feed != nil {
		o.OnRecord = func(r *http.Request, ip string, status int, dur time.Duration) {
			feed.Enqueue(analytics.EventFrom(r, ip, status, dur))
		}
	}
	return httpx.AccessLog(nil, o)
}

// feedPanics marks a panicking request as failed in the feed. One that panics
// after it began its answer keeps the status it sent, a 200, so the status
// alone would count it a success. A deliberate abort is no failure.
func feedPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				if err, _ := p.(error); !errors.Is(err, http.ErrAbortHandler) {
					analytics.SetError(r.Context(), "panic")
				}
				panic(p)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// clientIP is the caller's real address, never clientKey's /64, for the log and
// the feed: the feed's collector drops an event whose ip is no address, and keys
// addresses itself. A malformed forwarded entry falls back to the peer, so it
// cannot hide the request.
func clientIP(r *http.Request) string {
	ip := httpx.ClientIP(r, 1)
	if _, err := netip.ParseAddr(ip); err != nil {
		return httpx.ClientIP(r, 0)
	}
	return ip
}
