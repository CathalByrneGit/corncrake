// Package api is the HTTP interface.
package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"sort"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/CathalByrneGit/corncrake-sdk/tenant"
	"github.com/CathalByrneGit/corncrake-sdk/validator"

	"github.com/CathalByrneGit/corncrake/docs"
	"github.com/CathalByrneGit/corncrake/internal/auth"
	"github.com/CathalByrneGit/corncrake/internal/store"
	"github.com/CathalByrneGit/corncrake/internal/web"
)

// Version is the service version reported by the health check.
const Version = "2.0.0"

// Config is what the router needs.
type Config struct {
	Store        store.Store
	Keys         auth.Keys
	Proxies      web.Proxies
	RequireHTTPS bool
	MaxBody      int64   // bytes; 0 means 20 MB
	RatePerSec   float64 // 0 means 1
	RateBurst    float64 // 0 means 30
}

type server struct{ Config }

// New builds the router.
func New(c Config) http.Handler {
	if c.MaxBody == 0 {
		c.MaxBody = 20 << 20
	}
	if c.RatePerSec == 0 {
		c.RatePerSec = 1
	}
	if c.RateBurst == 0 {
		c.RateBurst = 30
	}
	s := &server{c}

	r := chi.NewRouter()
	r.Use(chimw.RequestID, logRequests, chimw.Recoverer, chimw.Timeout(30*time.Second), headers)
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		web.Error(w, http.StatusNotFound, "NOT_FOUND", "There is nothing at "+r.Method+" "+r.URL.Path)
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		web.Error(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", r.Method+" is not supported here")
	})

	// Load balancers check health over plain HTTP, so it comes before the HTTPS rule.
	r.Get("/corncrake/v1/health", func(w http.ResponseWriter, r *http.Request) {
		web.Data(w, http.StatusOK, map[string]string{"service": "Corncrake", "version": Version, "timestamp": time.Now().UTC().Format(time.RFC3339)})
	})

	r.Group(func(r chi.Router) {
		if c.RequireHTTPS {
			r.Use(web.RequireHTTPS(c.Proxies))
		}
		r.Use(web.RateLimit(c.Proxies, c.RatePerSec, c.RateBurst))
		r.Get("/api-docs", docs.Page)
		r.Get("/api-docs/openapi.yaml", docs.Spec)

		r.Group(func(r chi.Router) {
			r.Use(auth.Require(c.Keys, c.Store, c.Proxies))
			r.Post("/corncrake/v1/tokens/revoke", s.revoke)
			r.Route("/corncrake/v1/{tenantID}", func(r chi.Router) {
				r.Use(tenantAccess)
				r.Get("/lookups/periods", s.periods)
				r.Get("/lookups/{name}", s.lookup)
				r.Route("/submissions/{holding}", func(r chi.Router) {
					r.Use(ownHolding)
					r.Get("/", s.list)
					r.Route("/{period}/{run}", func(r chi.Router) {
						r.Use(validPath)
						r.Get("/", s.run)
						r.Post("/{id}", s.create)
						r.Get("/{id}", s.get)
						r.Get("/{id}/history", s.history)
					})
				})
			})
		})
	})
	return r
}

// ── Checks on the path ────────────────────────────────────────────────────────

func tenantAccess(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "tenantID")
		if !auth.From(r.Context()).May(id) {
			web.Error(w, http.StatusForbidden, "TENANT_NOT_ALLOWED", "This token does not cover the tenant "+id+".")
			return
		}
		if tenant.Get(id) == nil {
			web.Error(w, http.StatusNotFound, "UNKNOWN_TENANT", "There is no tenant "+id+" on this server.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func ownHolding(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := chi.URLParam(r, "holding"); h == "" || h != auth.From(r.Context()).Holding {
			web.Error(w, http.StatusForbidden, "FORBIDDEN", "This token is for a different holding number.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func validPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := tenant.Get(chi.URLParam(r, "tenantID"))
		p, err := tenant.ParsePeriod(chi.URLParam(r, "period"))
		switch {
		case err != nil:
			web.Error(w, http.StatusBadRequest, "INVALID_PERIOD", err.Error())
		case p.Kind != cfg.PeriodKind:
			web.Error(w, http.StatusBadRequest, "INVALID_PERIOD", cfg.ID+" is reported by "+string(cfg.PeriodKind)+".")
		case !validator.ID.MatchString(chi.URLParam(r, "run")):
			web.Error(w, http.StatusBadRequest, "INVALID_RUN", "A run reference has 1 to 50 letters, digits, - or _.")
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func key(r *http.Request) store.Key {
	return store.Key{Tenant: chi.URLParam(r, "tenantID"), Holding: chi.URLParam(r, "holding"), ID: chi.URLParam(r, "id")}
}

// ── Returns ───────────────────────────────────────────────────────────────────

type receipt struct {
	SubmissionID string         `json:"submissionId"`
	RunReference string         `json:"runReference"`
	Status       string         `json:"status"`
	ReceivedAt   time.Time      `json:"receivedAt"`
	ItemCount    int            `json:"itemCount"`
	Duplicate    bool           `json:"duplicate"`
	Warnings     []tenant.Issue `json:"warnings,omitempty"`
}

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	k, period, run := key(r), chi.URLParam(r, "period"), chi.URLParam(r, "run")
	if !validator.ID.MatchString(k.ID) {
		web.Error(w, http.StatusBadRequest, "INVALID_ID", "A submission ID has 1 to 50 letters, digits, - or _.")
		return
	}
	software, version := r.URL.Query().Get("softwareUsed"), r.URL.Query().Get("softwareVersion")
	if software == "" || version == "" || len(software) > 100 || len(version) > 100 {
		web.Error(w, http.StatusBadRequest, "MISSING_QUERY_PARAMS", "Give softwareUsed and softwareVersion, up to 100 characters each.")
		return
	}

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.MaxBody))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		web.Error(w, http.StatusRequestEntityTooLarge, "TOO_LARGE", "The return is larger than this server accepts.")
		return
	} else if err != nil {
		web.Error(w, http.StatusBadRequest, "INVALID_JSON", "The request body could not be read.")
		return
	}
	var sub tenant.Submission
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sub); err != nil {
		web.Error(w, http.StatusBadRequest, "INVALID_JSON", "The body is not a valid return: "+err.Error())
		return
	}
	if dec.Decode(new(json.RawMessage)) != io.EOF {
		web.Error(w, http.StatusBadRequest, "INVALID_JSON", "There is something after the end of the return.")
		return
	}
	if sub.TenantID != k.Tenant || sub.HoldingNumber != k.Holding || sub.Period.String() != period {
		web.Error(w, http.StatusBadRequest, "PATH_MISMATCH", "The tenant, holding number and period in the body must match the address.")
		return
	}

	res, err := validator.Return(&sub)
	if err != nil {
		web.Error(w, http.StatusBadRequest, "INVALID", err.Error())
		return
	}
	if len(res.SchemaErrors) > 0 {
		web.Errors(w, http.StatusBadRequest, res.SchemaErrors, nil)
		return
	}
	if len(res.LogicErrors) > 0 {
		web.Errors(w, http.StatusUnprocessableEntity, res.LogicErrors, res.Warnings)
		return
	}
	if sub.Amends != "" && !s.canAmend(w, r, k, period, sub.Amends) {
		return
	}

	// Store the return as understood, so equal returns have equal hashes.
	body, err := json.Marshal(&sub)
	if err != nil {
		web.Error(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	sum := sha256.Sum256(body)
	items := len(sub.Records)
	if items == 0 {
		items = len(sub.Totals)
	}
	rec, created, err := s.Store.Create(r.Context(), &store.Record{
		Summary: store.Summary{SubmissionID: k.ID, TenantID: k.Tenant, RunReference: run, Period: period, ReturnType: sub.ReturnType,
			Amends: sub.Amends, Status: "RECEIVED", ReceivedAt: time.Now().UTC().Truncate(time.Microsecond), ItemCount: items},
		HoldingNumber: k.Holding, SoftwareUsed: software, SoftwareVersion: version,
		Warnings: res.Warnings, Body: body, Hash: hex.EncodeToString(sum[:]),
	})
	if errors.Is(err, store.ErrConflict) {
		web.Error(w, http.StatusConflict, "SUBMISSION_ID_REUSED",
			"This submission ID already holds a different return. Nothing was saved. Use a new ID; to correct a return, send an AMENDED one that names it.")
		return
	}
	if err != nil {
		web.Unavailable(w, r, err)
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	web.Data(w, status, receipt{rec.SubmissionID, rec.RunReference, rec.Status, rec.ReceivedAt, rec.ItemCount, !created, rec.Warnings})
}

// canAmend checks that the amended return exists, is for the same period and has
// not been amended already. It writes the refusal itself.
func (s *server) canAmend(w http.ResponseWriter, r *http.Request, k store.Key, period, amends string) bool {
	list, err := s.Store.List(r.Context(), store.Filter{Tenant: k.Tenant, Holding: k.Holding, Period: period})
	if err != nil {
		web.Unavailable(w, r, err)
		return false
	}
	found := false
	for _, x := range list {
		found = found || (x.SubmissionID == amends && amends != k.ID)
		if x.Amends == amends && x.SubmissionID != k.ID {
			web.Error(w, http.StatusConflict, "ALREADY_AMENDED", "Submission "+amends+" has already been amended by "+x.SubmissionID+". Amend that one instead.")
			return false
		}
	}
	if !found {
		web.Error(w, http.StatusUnprocessableEntity, "AMENDS_NOT_FOUND", "There is no submission "+amends+" for this employer and period.")
	}
	return found
}

func (s *server) get(w http.ResponseWriter, r *http.Request) {
	rec, err := s.Store.Get(r.Context(), key(r))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		web.Unavailable(w, r, err)
		return
	}
	// A wrong period or run in the address is a wrong address.
	if err != nil || rec.Period != chi.URLParam(r, "period") || rec.RunReference != chi.URLParam(r, "run") {
		web.Error(w, http.StatusNotFound, "NOT_FOUND", "There is no such submission.")
		return
	}
	list, err := s.Store.List(r.Context(), store.Filter{Tenant: rec.TenantID, Holding: rec.HoldingNumber, Period: rec.Period})
	if err != nil {
		web.Unavailable(w, r, err)
		return
	}
	store.MarkCurrent(list)
	for _, x := range list {
		if x.SubmissionID == rec.SubmissionID {
			rec.Current = x.Current
		}
	}
	web.Data(w, http.StatusOK, rec)
}

func (s *server) run(w http.ResponseWriter, r *http.Request) {
	k, run := key(r), chi.URLParam(r, "run")
	list, err := s.Store.List(r.Context(), store.Filter{Tenant: k.Tenant, Holding: k.Holding, Period: chi.URLParam(r, "period")})
	if err != nil {
		web.Unavailable(w, r, err)
		return
	}
	store.MarkCurrent(list)
	out, items := []store.Summary{}, 0
	for _, x := range list {
		if x.RunReference == run {
			out = append(out, x)
			items += x.ItemCount
		}
	}
	if len(out) == 0 {
		web.Error(w, http.StatusNotFound, "NOT_FOUND", "There is no such run.")
		return
	}
	web.Data(w, http.StatusOK, map[string]any{"runReference": run, "totalSubmissions": len(out), "totalItems": items, "submissions": out})
}

func (s *server) list(w http.ResponseWriter, r *http.Request) {
	k, period := key(r), r.URL.Query().Get("period")
	if period != "" {
		if _, err := tenant.ParsePeriod(period); err != nil {
			web.Error(w, http.StatusBadRequest, "INVALID_PERIOD", err.Error())
			return
		}
	}
	list, err := s.Store.List(r.Context(), store.Filter{Tenant: k.Tenant, Holding: k.Holding, Period: period})
	if err != nil {
		web.Unavailable(w, r, err)
		return
	}
	store.MarkCurrent(list)
	web.List(w, list, len(list))
}

// history gives the original return and every amendment in its chain, oldest first.
func (s *server) history(w http.ResponseWriter, r *http.Request) {
	k := key(r)
	list, err := s.Store.List(r.Context(), store.Filter{Tenant: k.Tenant, Holding: k.Holding, Period: chi.URLParam(r, "period")})
	if err != nil {
		web.Unavailable(w, r, err)
		return
	}
	store.MarkCurrent(list)
	chain := map[string]bool{}
	for _, x := range list {
		if x.SubmissionID == k.ID && x.RunReference == chi.URLParam(r, "run") {
			chain[k.ID] = true
		}
	}
	if len(chain) == 0 {
		web.Error(w, http.StatusNotFound, "NOT_FOUND", "There is no such submission.")
		return
	}
	for grew := true; grew; { // follow links both ways until nothing new turns up
		grew = false
		for _, x := range list {
			if x.Amends != "" && chain[x.SubmissionID] != chain[x.Amends] {
				chain[x.SubmissionID], chain[x.Amends], grew = true, true, true
			}
		}
	}
	out := []store.Summary{}
	for _, x := range list {
		if chain[x.SubmissionID] {
			out = append(out, x)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ReceivedAt.Before(out[j].ReceivedAt) })
	web.List(w, out, len(out))
}

// ── Lookups ───────────────────────────────────────────────────────────────────

func (s *server) lookup(w http.ResponseWriter, r *http.Request) {
	fn := tenant.Get(chi.URLParam(r, "tenantID")).Lookups[chi.URLParam(r, "name")]
	if fn == nil {
		web.Error(w, http.StatusNotFound, "UNKNOWN_LOOKUP", "This tenant has no such lookup.")
		return
	}
	data := fn(r.URL.Query())
	if v := reflect.ValueOf(data); v.Kind() == reflect.Slice {
		web.List(w, data, v.Len())
		return
	}
	web.Data(w, http.StatusOK, data)
}

// periods lists the current period and the four before it.
func (s *server) periods(w http.ResponseWriter, r *http.Request) {
	type entry struct {
		Period string `json:"period"`
		First  string `json:"firstDay"`
		Last   string `json:"lastDay"`
		Ended  bool   `json:"ended"`
	}
	now := time.Now().UTC()
	p := tenant.Containing(tenant.Get(chi.URLParam(r, "tenantID")).PeriodKind, now)
	out := []entry{}
	for i := 0; i < 5; i++ {
		out = append(out, entry{p.String(), p.First().Format("2006-01-02"), p.Last().Format("2006-01-02"), i > 0})
		p = p.Previous()
	}
	web.List(w, out, len(out))
}

// ── Tokens ────────────────────────────────────────────────────────────────────

// revoke cancels the token that makes the request. A token with the admin role
// can instead cancel another by its jti claim.
func (s *server) revoke(w http.ResponseWriter, r *http.Request) {
	who := auth.From(r.Context())
	id, expires := who.TokenID, who.Expires
	var body struct {
		JTI     string    `json:"jti"`
		Expires time.Time `json:"expiresAt"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil && err != io.EOF {
		web.Error(w, http.StatusBadRequest, "INVALID_JSON", "Send nothing to cancel this token, or jti and expiresAt to cancel another.")
		return
	}
	if body.JTI != "" && body.JTI != who.TokenID {
		if !who.Admin {
			web.Error(w, http.StatusForbidden, "FORBIDDEN", "Only an admin token can cancel another token.")
			return
		}
		if len(body.JTI) > 200 || !body.Expires.After(time.Now()) {
			web.Error(w, http.StatusBadRequest, "INVALID", "Give the jti and the token's expiresAt, in the future.")
			return
		}
		id, expires = body.JTI, body.Expires
	}
	// Keep the entry past the leeway allowed when expiry is checked.
	if err := s.Store.Revoke(r.Context(), id, expires.Add(time.Minute)); err != nil {
		web.Unavailable(w, r, err)
		return
	}
	slog.Info("TOKEN_REVOKED", "jti", id, "by", who.Holding, "admin", who.Admin)
	web.Data(w, http.StatusOK, map[string]string{"revoked": id})
}

// ── Middleware ────────────────────────────────────────────────────────────────

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ww, start := chimw.NewWrapResponseWriter(w, r.ProtoMajor), time.Now()
		next.ServeHTTP(ww, r)
		slog.Info("request", "method", r.Method, "path", r.URL.Path, "status", ww.Status(), "bytes", ww.BytesWritten(),
			"ms", time.Since(start).Milliseconds(), "reqId", chimw.GetReqID(r.Context()))
	})
}

func headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}
