package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/CathalByrneGit/corncrake-sdk/tenant"
	_ "github.com/CathalByrneGit/corncrake-sdk/tenants/all"

	"github.com/CathalByrneGit/corncrake/internal/api"
	"github.com/CathalByrneGit/corncrake/internal/auth"
	"github.com/CathalByrneGit/corncrake/internal/store"
	"github.com/CathalByrneGit/corncrake/internal/web"
)

const (
	secret = "a-test-secret-that-is-long-enough-to-use"
	gpg    = "ie-gender-pay-gap"
	errID  = "revenue-err"
	A, B   = "1234567T", "7654321W"
	sw     = "?softwareUsed=t&softwareVersion=1"
)

type env struct {
	t *testing.T
	h http.Handler
}

func newEnv(t *testing.T, change ...func(*api.Config)) env {
	c := api.Config{Store: testStore(t), Keys: auth.Keys{Secret: []byte(secret)}, RatePerSec: 1e6, RateBurst: 1e6}
	for _, f := range change {
		f(&c)
	}
	return env{t, api.New(c)}
}

// testStore uses a real database when TEST_DATABASE_URL is set.
func testStore(t *testing.T) store.Store {
	driver, dsn := "memory", ""
	if u := os.Getenv("TEST_DATABASE_URL"); u != "" {
		driver, dsn = os.Getenv("TEST_DB_DRIVER"), u
	}
	s, err := store.Open(context.Background(), driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func token(holding string, tenants ...string) string {
	return sign(jwt.MapClaims{"holdingNumber": holding, "tenants": tenants, "exp": time.Now().Add(time.Hour).Unix(), "jti": fmt.Sprint(holding, tenants, time.Now().UnixNano())})
}

func sign(c jwt.MapClaims) string {
	s, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString([]byte(secret))
	return s
}

type reply struct {
	code int
	body string
	Data json.RawMessage
	Errs []tenant.Issue `json:"errors"`
}

func (e env) do(method, path, tok string, body any) reply {
	e.t.Helper()
	var b []byte
	switch v := body.(type) {
	case nil:
	case string:
		b = []byte(v)
	default:
		b, _ = json.Marshal(v)
	}
	r := httptest.NewRequest(method, "/corncrake/v1/"+path, bytes.NewReader(b))
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	out := reply{code: w.Code, body: w.Body.String()}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

func (e env) want(r reply, code int, errCode string) {
	e.t.Helper()
	got := ""
	if len(r.Errs) > 0 {
		got = r.Errs[0].Code
	}
	if r.code != code || got != errCode {
		e.t.Errorf("got %d %s, want %d %s: %.300s", r.code, got, code, errCode, r.body)
	}
}

func ret(holding string, year int, gap float64) *tenant.Submission {
	return &tenant.Submission{TenantID: gpg, HoldingNumber: holding, Period: tenant.Year(year), ReturnType: tenant.Original,
		Totals: map[string]float64{"Employees": 60, "EmployeesMale": 30, "EmployeesFemale": 30, "MeanHourlyGap": gap},
		Info:   map[string]string{"SnapshotDate": fmt.Sprintf("%d-06-15", year)}}
}

// unique keeps test runs apart when the database is real.
var n = time.Now().UnixNano()

func unique(s string) string { n++; return fmt.Sprintf("%s-%d", s, n) }

func at(holding, rest string) string { return gpg + "/submissions/" + holding + rest }

func TestEmployersAreKeptApart(t *testing.T) {
	e := newEnv(t)
	a, b := token(A, gpg), token(B, gpg)
	id, run := unique("S"), unique("R")
	p := "/2026/" + run + "/" + id
	e.want(e.do("POST", at(A, p)+sw, a, ret(A, 2026, 4)), 201, "")

	e.want(e.do("GET", at(B, "/2026/"+run), b, nil), 404, "NOT_FOUND")
	e.want(e.do("GET", at(B, p), b, nil), 404, "NOT_FOUND")
	e.want(e.do("GET", at(A, p), b, nil), 403, "FORBIDDEN")
	e.want(e.do("GET", at(A, "/2026/"+run), b, nil), 403, "FORBIDDEN")
	e.want(e.do("GET", at(A, ""), b, nil), 403, "FORBIDDEN")
	e.want(e.do("POST", at(A, p)+sw, b, ret(A, 2026, 4)), 403, "FORBIDDEN")

	// The same submission ID from another employer is a separate return.
	e.want(e.do("POST", at(B, p)+sw, b, ret(B, 2026, 9)), 201, "")
	for _, x := range []struct{ h, tok, gap string }{{A, a, `"MeanHourlyGap":4`}, {B, b, `"MeanHourlyGap":9`}} {
		r := e.do("GET", at(x.h, p), x.tok, nil)
		if r.code != 200 || !strings.Contains(strings.ReplaceAll(r.body, " ", ""), x.gap) {
			t.Errorf("%s: %s", x.h, r.body)
		}
	}
}

func TestTenantsAreKeptApart(t *testing.T) {
	e := newEnv(t)
	both := token(A, gpg, errID)
	p := "/2026/" + unique("R") + "/" + unique("S")
	e.want(e.do("POST", at(A, p)+sw, both, ret(A, 2026, 4)), 201, "")
	e.want(e.do("GET", errID+"/submissions/"+A+p, both, nil), 404, "NOT_FOUND")
	if r := e.do("GET", errID+"/submissions/"+A, both, nil); strings.Contains(r.body, gpg) {
		t.Errorf("another tenant's returns are listed: %s", r.body)
	}
	e.want(e.do("GET", gpg+"/submissions/"+A, token(A, errID), nil), 403, "TENANT_NOT_ALLOWED")
	e.want(e.do("GET", gpg+"/lookups/periods", token(A), nil), 403, "TENANT_NOT_ALLOWED")
	e.want(e.do("GET", "ghost/submissions/"+A, token(A, "ghost"), nil), 404, "UNKNOWN_TENANT")
	// A body meant for one tenant cannot be stored under another.
	e.want(e.do("POST", errID+"/submissions/"+A+"/2026/R/S"+sw, both, ret(A, 2026, 4)), 400, "PATH_MISMATCH")
}

func TestRepeatsAndReusedIDs(t *testing.T) {
	e := newEnv(t)
	a := token(A, gpg)
	p := "/2026/" + unique("R") + "/" + unique("S")
	first := e.do("POST", at(A, p)+sw, a, ret(A, 2026, 4))
	e.want(first, 201, "")
	again := e.do("POST", at(A, p)+sw, a, ret(A, 2026, 4))
	e.want(again, 200, "")
	var x, y struct {
		ReceivedAt string
		Duplicate  bool
	}
	json.Unmarshal(first.Data, &x)
	json.Unmarshal(again.Data, &y)
	if x.ReceivedAt != y.ReceivedAt || x.Duplicate || !y.Duplicate {
		t.Errorf("a repeat should return the original receipt: %+v %+v", x, y)
	}
	e.want(e.do("POST", at(A, p)+sw, a, ret(A, 2026, 5)), 409, "SUBMISSION_ID_REUSED")
	if r := e.do("GET", at(A, p), a, nil); !strings.Contains(strings.ReplaceAll(r.body, " ", ""), `"MeanHourlyGap":4`) {
		t.Errorf("the stored return changed: %s", r.body)
	}
}

func TestAmendments(t *testing.T) {
	e := newEnv(t)
	h := fmt.Sprintf("%dT", 1000000+time.Now().UnixNano()%8999999)
	a := token(h, gpg)
	send := func(id, amends string, year int, gap float64) reply {
		s := ret(h, year, gap)
		if amends != "" {
			s.ReturnType, s.Amends = tenant.Amended, amends
		}
		return e.do("POST", at(h, fmt.Sprintf("/%d/R/%s", year, id))+sw, a, s)
	}
	e.want(send("S1", "", 2026, 4), 201, "")
	e.want(send("X", "", 2026, 1), 201, "") // unrelated
	e.want(send("S2", "nope", 2026, 5), 422, "AMENDS_NOT_FOUND")
	e.want(send("S2", "S1", 2025, 5), 422, "AMENDS_NOT_FOUND") // other period
	e.want(send("S2", "S2", 2026, 5), 422, "AMENDS_NOT_FOUND") // itself
	e.want(send("S2", "S1", 2026, 5), 201, "")
	e.want(send("S2", "S1", 2026, 5), 200, "") // a retry still works
	e.want(send("S3", "S1", 2026, 6), 409, "ALREADY_AMENDED")
	e.want(send("S3", "S2", 2026, 6), 201, "")
	for _, id := range []string{"S1", "S2", "S3"} {
		var list []store.Summary
		json.Unmarshal(e.do("GET", at(h, "/2026/R/"+id+"/history"), a, nil).Data, &list)
		got := ""
		for _, x := range list {
			got += fmt.Sprintf("%s:%v ", x.SubmissionID, x.Current)
		}
		if got != "S1:false S2:false S3:true " {
			t.Errorf("history from %s: %s", id, got)
		}
	}
	bad := ret(h, 2026, 1)
	bad.Amends = "S1"
	e.want(e.do("POST", at(h, "/2026/R/S9")+sw, a, bad), 400, "INVALID_VALUE")
}

func TestBadRequests(t *testing.T) {
	e := newEnv(t, func(c *api.Config) { c.MaxBody = 2000 })
	a := token(A, gpg, "cso-ehecs")
	ok := ret(A, 2026, 4)
	e.want(e.do("POST", at(A, "/banana/R/S")+sw, a, ok), 400, "INVALID_PERIOD")
	e.want(e.do("POST", at(A, "/2026-Q1/R/S")+sw, a, ok), 400, "INVALID_PERIOD")
	e.want(e.do("POST", at(A, "/2025/R/S")+sw, a, ok), 400, "PATH_MISMATCH")
	e.want(e.do("POST", at(A, "/2026/R/S")+sw, a, ret(B, 2026, 4)), 400, "PATH_MISMATCH")
	e.want(e.do("POST", at(A, "/2026/R/S!")+sw, a, ok), 400, "INVALID_ID")
	e.want(e.do("POST", at(A, "/2026/R/S"), a, ok), 400, "MISSING_QUERY_PARAMS")
	e.want(e.do("POST", at(A, "/2026/R/S")+sw, a, "{"), 400, "INVALID_JSON")
	e.want(e.do("POST", at(A, "/2026/R/S")+sw, a, `{"employees":[]}`), 400, "INVALID_JSON")
	e.want(e.do("POST", at(A, "/2026/R/S")+sw, a, strings.Repeat(" ", 3000)), 413, "TOO_LARGE")
	e.want(e.do("GET", at(A, "?period=x"), a, nil), 400, "INVALID_PERIOD")

	// Totals-only tenants refuse individual rows, whoever sends them.
	people := ret(A, 2026, 4)
	people.Records = []tenant.Record{tenant.NewRecord(map[string]any{"EmployeeRef": "1"})}
	e.want(e.do("POST", at(A, "/2026/R/S")+sw, a, people), 400, "INDIVIDUAL_RECORDS")
	e.want(e.do("POST", "cso-ehecs/submissions/"+A+"/2026-Q1/R/S"+sw, a, map[string]any{"tenantId": "cso-ehecs", "holdingNumber": A,
		"period": "2026-Q1", "returnType": "ORIGINAL", "totals": map[string]int{"FstFtMg": 1}}), 422, "MISSING_TOTAL")
}

func TestTokens(t *testing.T) {
	e := newEnv(t)
	later := time.Now().Add(time.Hour).Unix()
	base := func(c jwt.MapClaims) jwt.MapClaims {
		c["tenants"] = []string{gpg}
		return c
	}
	get := func(tok string) reply { return e.do("GET", at(A, ""), tok, nil) }
	e.want(get(""), 401, "UNAUTHORISED")
	e.want(get("rubbish"), 401, "INVALID_TOKEN")
	e.want(get(sign(base(jwt.MapClaims{"holdingNumber": A}))), 401, "INVALID_TOKEN") // no expiry
	e.want(get(sign(base(jwt.MapClaims{"exp": later}))), 401, "INVALID_TOKEN")       // no holding number
	e.want(get(sign(base(jwt.MapClaims{"holdingNumber": A, "exp": time.Now().Add(-time.Hour).Unix()}))), 401, "TOKEN_EXPIRED")
	none, _ := jwt.NewWithClaims(jwt.SigningMethodNone, base(jwt.MapClaims{"holdingNumber": A, "exp": later})).SignedString(jwt.UnsafeAllowNoneSignatureType)
	e.want(get(none), 401, "INVALID_TOKEN")

	for _, c := range []jwt.MapClaims{{"holdingNumber": A, "exp": later, "jti": unique("j")}, {"holdingNumber": A, "exp": later, "iat": n}} {
		tok := sign(base(c))
		e.want(get(tok), 200, "")
		e.want(e.do("POST", "tokens/revoke", tok, nil), 200, "")
		e.want(get(tok), 401, "TOKEN_REVOKED")
	}
	victim := unique("victim")
	vt := sign(base(jwt.MapClaims{"holdingNumber": A, "exp": later, "jti": victim}))
	cancel := map[string]any{"jti": victim, "expiresAt": time.Now().Add(time.Hour)}
	e.want(e.do("POST", "tokens/revoke", token(B, gpg), cancel), 403, "FORBIDDEN")
	e.want(get(vt), 200, "")
	admin := sign(jwt.MapClaims{"role": "admin", "exp": later, "jti": unique("admin")})
	e.want(e.do("POST", "tokens/revoke", admin, cancel), 200, "")
	e.want(e.do("POST", "tokens/revoke", admin, cancel), 200, "")
	e.want(get(vt), 401, "TOKEN_REVOKED")
	e.want(get(admin), 403, "TENANT_NOT_ALLOWED")
}

// down is a store whose database has gone away.
type down struct {
	store.Store
	auth bool
}

var errDown = errors.New("connection refused")

func (down) Create(context.Context, *store.Record) (*store.Record, bool, error) {
	return nil, false, errDown
}
func (down) Get(context.Context, store.Key) (*store.Record, error)       { return nil, errDown }
func (down) List(context.Context, store.Filter) ([]store.Summary, error) { return nil, errDown }
func (d down) IsRevoked(context.Context, string) (bool, error) {
	if d.auth {
		return false, errDown
	}
	return false, nil
}

func TestDatabaseFailureIsReportedAsSuch(t *testing.T) {
	for _, d := range []down{{}, {auth: true}} {
		e := newEnv(t, func(c *api.Config) { c.Store = d })
		a := token(A, gpg)
		for _, p := range []string{"", "/2026/R", "/2026/R/S", "/2026/R/S/history"} {
			e.want(e.do("GET", at(A, p), a, nil), 503, "STORE_UNAVAILABLE")
		}
		e.want(e.do("POST", at(A, "/2026/R/S")+sw, a, ret(A, 2026, 4)), 503, "STORE_UNAVAILABLE")
	}
}

func TestProxyHeaders(t *testing.T) {
	trusted, err := web.ParseProxies("10.0.0.0/8, 192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	call := func(h http.Handler, peer, xff, proto string) int {
		r := httptest.NewRequest("GET", "/api-docs/openapi.yaml", nil)
		r.RemoteAddr = peer + ":1"
		r.Header.Set("X-Forwarded-For", xff)
		r.Header.Set("X-Forwarded-Proto", proto)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	limited := func() http.Handler {
		return newEnv(t, func(c *api.Config) { c.Proxies = trusted; c.RateBurst = 3; c.RatePerSec = .001 }).h
	}
	count := func(h http.Handler, peer string, xff func(int) string) (ok int) {
		for i := 0; i < 10; i++ {
			if call(h, peer, xff(i), "https") == 200 {
				ok++
			}
		}
		return ok
	}
	if got := count(limited(), "203.0.113.9", func(i int) string { return fmt.Sprintf("198.51.100.%d", i) }); got != 3 {
		t.Errorf("a made-up address got %d requests through, want 3", got)
	}
	if got := count(limited(), "10.1.1.1", func(i int) string { return fmt.Sprintf("198.51.100.%d, 203.0.113.9", i) }); got != 3 {
		t.Errorf("a made-up address behind the proxy got %d through, want 3", got)
	}
	if got := count(limited(), "10.1.1.1", func(i int) string { return fmt.Sprintf("203.0.113.%d, 10.2.2.2", i) }); got != 10 {
		t.Errorf("separate callers behind the proxy share a limit: %d, want 10", got)
	}
	h := newEnv(t, func(c *api.Config) { c.Proxies = trusted; c.RequireHTTPS = true }).h
	for _, c := range []struct {
		peer, proto string
		want        int
	}{{"10.1.1.1", "https", 200}, {"10.1.1.1", "http", 400}, {"10.1.1.1", "", 400}, {"203.0.113.9", "https", 400}} {
		if got := call(h, c.peer, "", c.proto); got != c.want {
			t.Errorf("%+v: got %d", c, got)
		}
	}
}

func TestLookups(t *testing.T) {
	e := newEnv(t)
	tok := token(A, "cso-ehecs", gpg)
	for path, n := range map[string]string{"cso-ehecs/lookups/occupation-codes": `"count":9`, "cso-ehecs/lookups/occupation-codes?search=manager": `"count":1`,
		"cso-ehecs/lookups/occupation-codes?search=zzz": `"count":0`, "cso-ehecs/lookups/periods": `"count":5`, "cso-ehecs/lookups/schema-version": "EHECSTemplateV6"} {
		if r := e.do("GET", path, tok, nil); r.code != 200 || !strings.Contains(r.body, n) {
			t.Errorf("%s: %d %s", path, r.code, r.body)
		}
	}
	e.want(e.do("GET", gpg+"/lookups/occupation-codes", tok, nil), 404, "UNKNOWN_LOOKUP")
}
