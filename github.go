package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the GitHub REST API root.
const DefaultBaseURL = "https://api.github.com"

// Client reads organisations and repositories from the GitHub REST API. It uses
// net/http directly: the two endpoints needed here are a fraction of what a
// client library would bring, and the module stays dependency-free.
type Client struct {
	BaseURL string       // defaults to DefaultBaseURL
	Token   string       // a personal access token; required, the endpoints are authenticated
	HTTP    *http.Client // defaults to a client with a timeout
	Skip    Exclusions   // organisations to leave out of the inventory entirely

	// WaitBudget caps the cumulative retry waiting of this Client; zero means
	// defaultWaitBudget.
	WaitBudget time.Duration

	mu     sync.Mutex
	waited time.Duration
}

func (c *Client) base() string {
	if c.BaseURL != "" {
		return strings.TrimSuffix(c.BaseURL, "/")
	}
	return DefaultBaseURL
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// nextLink is the "next" relation of an RFC 5988 Link header. GitHub paginates
// with it, and following the header rather than incrementing a page counter is
// what stops the walk one page past the end instead of one page short of it.
var nextLink = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="next"`)

func nextPage(h http.Header) string {
	if m := nextLink.FindStringSubmatch(h.Get("Link")); m != nil {
		return m[1]
	}
	return ""
}

// attempts bounds how often one page is requested. The walk is ~370 requests;
// a single transport timeout or 5xx used to abort the whole run (2026-12-10:
// two runs in a row, each on a different organisation), so a transient failure
// is retried — a GET is idempotent — while any other answer fails at once.
const attempts = 3

// maxRetryAfter bounds a server-requested pause (RFC 9110 §10.2.3 sets none):
// a Retry-After of an hour must fail the run, not stall it.
const maxRetryAfter = 60 * time.Second

// drainLimit bounds how much of an unread error body is consumed so the
// connection can be reused; a larger body is abandoned with its connection.
const drainLimit = 64 << 10

// maxPageBytes is the largest 200 body read into memory: far above a page of
// 100 repositories (a few hundred KiB), so only a hostile or broken server
// reaches it. Exceeding it is a final error, never retried.
const maxPageBytes = 32 << 20

// defaultWaitBudget bounds the total time one Client spends waiting between
// attempts across the whole walk. maxRetryAfter limits one page; without this a
// degraded server could stretch ~370 pages to hours.
const defaultWaitBudget = 10 * time.Minute

func (c *Client) budget() time.Duration {
	if c.WaitBudget > 0 {
		return c.WaitBudget
	}
	return defaultWaitBudget
}

// spend reserves d of the wait budget, reporting false (and reserving nothing)
// when it would exceed it.
func (c *Client) spend(d time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.waited+d > c.budget() {
		return false
	}
	c.waited += d
	return true
}

// retryWait is the pause before attempt n+1; a variable so tests do not sleep.
var retryWait = func(n int) time.Duration { return time.Duration(n) * 2 * time.Second }

// pause waits d or until ctx ends; a variable so tests never sleep. The timer
// is stopped on every path, so a cancelled walk leaves none behind.
var pause = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// retryAfter reads a Retry-After value (RFC 9110 §10.2.3: HTTP-date /
// delay-seconds, the latter 1*DIGIT) as a pause capped at maxRetryAfter; ok is
// false for an absent, negative or malformed value. A date already past is a
// pause of zero.
func retryAfter(v string, now time.Time) (d time.Duration, ok bool) {
	v = strings.TrimSpace(v)
	s, err := strconv.ParseUint(v, 10, 63)
	if err == nil {
		return time.Duration(min(s, uint64(maxRetryAfter/time.Second))) * time.Second, true
	}
	if errors.Is(err, strconv.ErrRange) {
		return maxRetryAfter, true
	}
	t, err := http.ParseTime(v)
	if err != nil {
		return 0, false
	}
	return min(max(t.Sub(now), 0), maxRetryAfter), true
}

// get decodes one page into out and returns the URL of the next one, if any.
func (c *Client) get(ctx context.Context, u string, out any) (string, error) {
	var err error
	wait := time.Duration(-1)
	// The bound is in the loop header, not in an exit test, so the walk ends
	// after `attempts` requests whatever the body decides.
	for n := 1; n <= attempts; n++ {
		if n > 1 {
			if wait < 0 {
				wait = retryWait(n - 1)
			}
			if !c.spend(wait) {
				return "", fmt.Errorf("wait budget of %v spent: %w", c.budget(), err)
			}
			if pause(ctx, wait) != nil {
				return "", err
			}
		}
		next, w, retry, e := c.getOnce(ctx, u, out)
		if e == nil || !retry {
			return next, e
		}
		err, wait = e, w
	}
	return "", err
}

// getOnce makes one request; retry reports whether its failure is transient and
// wait the pause the server asked for, or -1 when it asked for none.
func (c *Client) getOnce(ctx context.Context, u string, out any) (next string, wait time.Duration, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", -1, false, fmt.Errorf("request %s: %w", u, err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return "", -1, true, fmt.Errorf("get %s: %w", u, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.CopyN(io.Discard, resp.Body, drainLimit)
		wait = -1
		d, asked := retryAfter(resp.Header.Get("Retry-After"), time.Now())
		if asked {
			wait = d
		}
		// 429 is a rate limit; GitHub's secondary limit answers 403 with a
		// Retry-After. A 403 without one is a refusal and stays final.
		retry = resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests ||
			(resp.StatusCode == http.StatusForbidden && asked)
		return "", wait, retry, fmt.Errorf("get %s: %s", u, resp.Status)
	}
	// One byte past the ceiling tells "exactly maxPageBytes" from "more".
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes+1))
	if err != nil {
		// The connection broke mid-body: transport, not content.
		return "", -1, true, fmt.Errorf("read %s: %w", u, err)
	}
	if len(body) > maxPageBytes {
		return "", -1, false, fmt.Errorf("get %s: body exceeds %d bytes", u, maxPageBytes)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return "", -1, false, fmt.Errorf("decode %s: %w", u, err)
	}
	return nextPage(resp.Header), -1, false, nil
}

// Orgs lists the organisations the token's user belongs to.
//
// It reads /user/orgs rather than /users/{user}/orgs on purpose: the latter
// returns only public memberships, and reports nothing at all for an account
// whose memberships are private — an empty list that looks like an answer.
func (c *Client) Orgs(ctx context.Context) ([]string, error) {
	u := c.base() + "/user/orgs?per_page=100"
	var out []string
	for u != "" {
		var page []struct {
			Login string `json:"login"`
		}
		next, err := c.get(ctx, u, &page)
		if err != nil {
			return nil, err
		}
		for _, o := range page {
			out = append(out, o.Login)
		}
		u = next
	}
	return out, nil
}

// advisoryFork matches the temporary private fork GitHub creates for a draft
// security advisory: `<repo>-ghsa-<id>`, the id being three dash-separated
// groups of four characters. Its name IS the advisory ID,
// so writing it to the public inventory would announce an undisclosed
// vulnerability (2026-12-10: two such forks of go-authn/bridge appeared).
var advisoryFork = regexp.MustCompile(`(?i)-ghsa(-[0-9a-z]{4}){3}$`)

// Repos lists every repository of org the token can see, public and private
// alike. Private ones are kept in the inventory and dropped at count time, so
// that a private repository is visibly excluded rather than merely absent —
// except a private security-advisory fork, which is never recorded at all.
func (c *Client) Repos(ctx context.Context, org string) ([]Repo, error) {
	u := fmt.Sprintf("%s/orgs/%s/repos?per_page=100&type=all", c.base(), url.PathEscape(org))
	var out []Repo
	for u != "" {
		var page []struct {
			Name     string `json:"name"`
			Private  bool   `json:"private"`
			Archived bool   `json:"archived"`
			Fork     bool   `json:"fork"`
			Language string `json:"language"`
		}
		next, err := c.get(ctx, u, &page)
		if err != nil {
			return nil, err
		}
		for _, r := range page {
			if r.Private && advisoryFork.MatchString(r.Name) {
				continue
			}
			out = append(out, Repo{
				Org: org, Name: r.Name, Private: r.Private,
				Archived: r.Archived, Fork: r.Fork, Language: r.Language,
			})
		}
		u = next
	}
	return out, nil
}

// FetchInventory reads every organisation and its repositories, apart from the
// ones in Skip: those are not fetched at all, so their repositories are never
// held in memory, let alone written to the inventory.
//
// The walk is sequential. It is a few hundred requests against a 5000-per-hour
// budget and runs when the map is regenerated, not in a request path; fanning it
// out would trade a minute for the chance of a partial inventory, and a partial
// inventory is what silently drops an organisation from the published map.
func (c *Client) FetchInventory(ctx context.Context) (Inventory, error) {
	orgs, err := c.Orgs(ctx)
	if err != nil {
		return nil, err
	}
	inv := Inventory{}
	for _, org := range orgs {
		if c.Skip.Excludes(org) {
			continue
		}
		repos, err := c.Repos(ctx, org)
		if err != nil {
			return nil, err
		}
		inv[org] = repos
	}
	return inv, nil
}
