package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/oplify/oplify-agent/internal/config"
	"github.com/oplify/oplify-agent/internal/llm"
	"github.com/oplify/oplify-agent/internal/store"
)

const (
	maxFetchBytes = 2 << 20 // 2 MB cap prevents OOM on large pages
	maxTextChars  = 6000
)

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// Registry holds all enabled tools and executes them with chat-scoped context.
type Registry struct {
	store       *store.Store
	safeClient  *http.Client
	apiClient   *http.Client
	braveAPIKey string
	tavilyKey   string
	emailCfg    config.EmailConfig
	resendURL   string
	sendEmailFn func(ctx context.Context, cfg config.EmailConfig, subject, body string) error
	nowFn       func() time.Time
}

// NewRegistry creates a tool registry backed by store and optional search API keys.
func NewRegistry(st *store.Store, braveKey, tavilyKey string) *Registry {
	r := &Registry{
		store:       st,
		safeClient:  NewSSRFProtectedClient(20 * time.Second),
		apiClient:   &http.Client{Timeout: 20 * time.Second},
		braveAPIKey: strings.TrimSpace(braveKey),
		tavilyKey:   strings.TrimSpace(tavilyKey),
		nowFn:       time.Now,
	}
	r.sendEmailFn = r.sendEmailDefault
	return r
}

// SetEmail enables outbound email delivery to the configured allowlisted recipient.
func (r *Registry) SetEmail(cfg config.EmailConfig) {
	r.emailCfg = cfg
}

// NewSSRFProtectedClient builds an HTTP client that blocks private, loopback, and link-local IPs
// (including cloud metadata endpoints such as 169.254.169.254) across DNS resolution and redirects.
func NewSSRFProtectedClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("no IPs resolved for %s", host)
			}
			var safeIP net.IP
			for _, ipAddr := range ips {
				if IsBlockedIP(ipAddr.IP) {
					return nil, fmt.Errorf("blocked target IP %s for host %s", ipAddr.IP.String(), host)
				}
				if safeIP == nil {
					safeIP = ipAddr.IP
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(safeIP.String(), port))
		},
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("unsupported redirect scheme %q", req.URL.Scheme)
			}
			return nil
		},
	}
}

// IsBlockedIP returns true if ip belongs to loopback, private, link-local, multicast, or CGNAT ranges.
func IsBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || !ip.IsGlobalUnicast() {
		return true
	}
	if addr, ok := netip.AddrFromSlice(ip); ok && cgnatPrefix.Contains(addr.Unmap()) {
		return true
	}
	return false
}

// Definitions returns the OpenAI-format tool definitions exposed to the LLM.
func (r *Registry) Definitions() []llm.ToolDef {
	defs := []llm.ToolDef{
		{
			Type: "function",
			Function: llm.FunctionDef{
				Name:        "web_search",
				Description: "Search the web for current information using a search API.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string", "description": "Search query string"},
					},
					"required": []string{"query"},
				},
			},
		},
		{
			Type: "function",
			Function: llm.FunctionDef{
				Name:        "fetch_url",
				Description: "Fetch a public HTTP/HTTPS webpage or RSS/JSON feed and extract readable text.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"url": map[string]any{"type": "string", "description": "Public http:// or https:// URL to fetch"},
					},
					"required": []string{"url"},
				},
			},
		},
		{
			Type: "function",
			Function: llm.FunctionDef{
				Name:        "memory_save",
				Description: "Save a durable user fact ('profile') or searchable note ('note') to persistent memory.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"kind":    map[string]any{"type": "string", "enum": []string{"profile", "note"}, "description": "Use 'profile' for core user preferences/facts, 'note' for general notes."},
						"content": map[string]any{"type": "string", "description": "Concise fact or note to remember"},
					},
					"required": []string{"content"},
				},
			},
		},
		{
			Type: "function",
			Function: llm.FunctionDef{
				Name:        "memory_search",
				Description: "Search persistent memories using space-separated keywords.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string", "description": "Keywords to search for"},
					},
					"required": []string{"query"},
				},
			},
		},
		{
			Type: "function",
			Function: llm.FunctionDef{
				Name:        "schedule_job",
				Description: "Create, list, or cancel reminders and recurring scheduled prompts.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"action":           map[string]any{"type": "string", "enum": []string{"create", "list", "cancel"}},
						"prompt":           map[string]any{"type": "string", "description": "What the agent should do or remind the user about when triggered"},
						"delay_minutes":    map[string]any{"type": "integer", "description": "Minutes from now for first run (for create)"},
						"interval_minutes": map[string]any{"type": "integer", "description": "Optional recurring interval in minutes (minimum 5; omit or 0 for one-off)"},
						"job_id":           map[string]any{"type": "integer", "description": "Schedule ID to cancel (for action='cancel')"},
					},
					"required": []string{"action"},
				},
			},
		},
	}
	if r.emailCfg.Enabled() {
		defs = append(defs, llm.ToolDef{
			Type: "function",
			Function: llm.FunctionDef{
				Name:        "email_send",
				Description: "Send an email to the user's configured email address (e.g. for digests, summaries, or alerts).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"subject": map[string]any{"type": "string", "description": "Short email subject line"},
						"body":    map[string]any{"type": "string", "description": "Markdown email body (automatically rendered to styled HTML + plain text)"},
					},
					"required": []string{"subject", "body"},
				},
			},
		})
	}
	return defs
}

// Execute runs the named tool with raw JSON arguments scoped to chatID.
func (r *Registry) Execute(ctx context.Context, chatID int64, name, argsJSON string) string {
	switch name {
	case "fetch_url":
		return r.execFetchURL(ctx, argsJSON)
	case "web_search":
		return r.execWebSearch(ctx, argsJSON)
	case "memory_save":
		return r.execMemorySave(ctx, chatID, argsJSON)
	case "memory_search":
		return r.execMemorySearch(ctx, chatID, argsJSON)
	case "schedule_job":
		return r.execScheduleJob(ctx, chatID, argsJSON)
	case "email_send":
		return r.execEmailSend(ctx, argsJSON)
	default:
		return fmt.Sprintf("error: unknown tool %q", name)
	}
}

func (r *Registry) execFetchURL(ctx context.Context, argsJSON string) string {
	var args struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return fmt.Sprintf("error: invalid arguments: %v", err)
	}
	u, err := url.Parse(strings.TrimSpace(args.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "error: url must be a valid http:// or https:// URL"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fmt.Sprintf("error: build request: %v", err)
	}
	req.Header.Set("User-Agent", "OplifyAgent/1.0 (+https://github.com/oplify/oplify-agent)")

	resp, err := r.safeClient.Do(req)
	if err != nil {
		return fmt.Sprintf("error: fetch failed: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes))
	if err != nil {
		return fmt.Sprintf("error: read body: %v", err)
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	text := string(body)
	if strings.Contains(ct, "html") || looksLikeHTML(text) {
		text = ExtractHTMLText(body)
	}
	text = collapseWhitespace(text)
	if len(text) > maxTextChars {
		text = text[:maxTextChars] + "\n...[truncated]"
	}
	return fmt.Sprintf("HTTP %d (%s)\n%s", resp.StatusCode, resp.Request.URL.String(), text)
}

func (r *Registry) execWebSearch(ctx context.Context, argsJSON string) string {
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return fmt.Sprintf("error: invalid arguments: %v", err)
	}
	q := strings.TrimSpace(args.Query)
	if q == "" {
		return "error: query cannot be empty"
	}

	if r.tavilyKey != "" {
		return r.searchTavily(ctx, q)
	}
	if r.braveAPIKey != "" {
		return r.searchBrave(ctx, q)
	}
	return "error: no search API key configured (set TAVILY_API_KEY or BRAVE_SEARCH_API_KEY); you can still use fetch_url on known URLs or RSS feeds"
}

func (r *Registry) searchTavily(ctx context.Context, query string) string {
	payload, _ := json.Marshal(map[string]any{
		"api_key":     r.tavilyKey,
		"query":       query,
		"max_results": 5,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", bytes.NewReader(payload))
	if err != nil {
		return fmt.Sprintf("error: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.apiClient.Do(req)
	if err != nil {
		return fmt.Sprintf("error: tavily request: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("error: tavily HTTP %d: %s", resp.StatusCode, string(body))
	}
	var parsed struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return fmt.Sprintf("error: parse tavily: %v", err)
	}
	var sb strings.Builder
	for i, res := range parsed.Results {
		fmt.Fprintf(&sb, "%d. %s\n   %s\n   %s\n", i+1, res.Title, res.URL, res.Content)
	}
	if sb.Len() == 0 {
		return "No search results found."
	}
	return sb.String()
}

func (r *Registry) searchBrave(ctx context.Context, query string) string {
	endpoint := "https://api.search.brave.com/res/v1/web/search?count=5&q=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Sprintf("error: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", r.braveAPIKey)

	resp, err := r.apiClient.Do(req)
	if err != nil {
		return fmt.Sprintf("error: brave request: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("error: brave HTTP %d: %s", resp.StatusCode, string(body))
	}
	var parsed struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return fmt.Sprintf("error: parse brave: %v", err)
	}
	var sb strings.Builder
	for i, res := range parsed.Web.Results {
		fmt.Fprintf(&sb, "%d. %s\n   %s\n   %s\n", i+1, res.Title, res.URL, res.Description)
	}
	if sb.Len() == 0 {
		return "No search results found."
	}
	return sb.String()
}

func (r *Registry) execMemorySave(ctx context.Context, chatID int64, argsJSON string) string {
	var args struct {
		Kind    string `json:"kind"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return fmt.Sprintf("error: invalid arguments: %v", err)
	}
	if strings.TrimSpace(args.Content) == "" {
		return "error: content cannot be empty"
	}
	if args.Kind == "" {
		args.Kind = "note"
	}
	id, err := r.store.SaveMemory(ctx, chatID, args.Kind, args.Content)
	if err != nil {
		return fmt.Sprintf("error: save memory: %v", err)
	}
	return fmt.Sprintf("saved %s memory #%d", args.Kind, id)
}

func (r *Registry) execMemorySearch(ctx context.Context, chatID int64, argsJSON string) string {
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return fmt.Sprintf("error: invalid arguments: %v", err)
	}
	rows, err := r.store.SearchMemories(ctx, chatID, args.Query, 8)
	if err != nil {
		return fmt.Sprintf("error: search memories: %v", err)
	}
	if len(rows) == 0 {
		return "No matching memories found."
	}
	var sb strings.Builder
	for _, m := range rows {
		fmt.Fprintf(&sb, "- [%s #%d] %s\n", m.Kind, m.ID, m.Content)
	}
	return sb.String()
}

func (r *Registry) execScheduleJob(ctx context.Context, chatID int64, argsJSON string) string {
	var args struct {
		Action          string `json:"action"`
		Prompt          string `json:"prompt"`
		DelayMinutes    int64  `json:"delay_minutes"`
		IntervalMinutes int64  `json:"interval_minutes"`
		JobID           int64  `json:"job_id"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return fmt.Sprintf("error: invalid arguments: %v", err)
	}

	switch args.Action {
	case "list":
		jobs, err := r.store.ListSchedules(ctx, chatID)
		if err != nil {
			return fmt.Sprintf("error: list jobs: %v", err)
		}
		if len(jobs) == 0 {
			return "No active scheduled jobs."
		}
		var sb strings.Builder
		for _, j := range jobs {
			next := time.Unix(j.NextRunAt, 0).Format(time.RFC3339)
			rec := "one-off"
			if j.IntervalSec > 0 {
				rec = "every " + strconv.FormatInt(j.IntervalSec/60, 10) + "m"
			}
			fmt.Fprintf(&sb, "- #%d (%s, next=%s): %s\n", j.ID, rec, next, j.Prompt)
		}
		return sb.String()

	case "cancel":
		if args.JobID <= 0 {
			return "error: job_id must be positive"
		}
		ok, err := r.store.DeleteSchedule(ctx, chatID, args.JobID)
		if err != nil {
			return fmt.Sprintf("error: cancel job: %v", err)
		}
		if !ok {
			return fmt.Sprintf("job #%d not found", args.JobID)
		}
		return fmt.Sprintf("cancelled job #%d", args.JobID)

	case "create":
		if strings.TrimSpace(args.Prompt) == "" {
			return "error: prompt is required"
		}
		if args.DelayMinutes <= 0 && args.IntervalMinutes <= 0 {
			return "error: delay_minutes or interval_minutes must be positive"
		}
		var intervalSec int64
		if args.IntervalMinutes > 0 {
			if args.IntervalMinutes < 5 {
				return "error: minimum recurring interval_minutes is 5"
			}
			intervalSec = args.IntervalMinutes * 60
		}
		delay := args.DelayMinutes
		if delay <= 0 {
			delay = args.IntervalMinutes
		}
		nextRun := r.nowFn().Add(time.Duration(delay) * time.Minute)
		id, err := r.store.CreateSchedule(ctx, chatID, args.Prompt, nextRun, intervalSec)
		if err != nil {
			return fmt.Sprintf("error: create schedule: %v", err)
		}
		return fmt.Sprintf("scheduled job #%d for %s", id, nextRun.Format(time.RFC3339))

	default:
		return fmt.Sprintf("error: invalid action %q (must be create, list, or cancel)", args.Action)
	}
}

// ExtractHTMLText parses HTML and returns visible text, omitting script/style/noscript/svg elements.
func ExtractHTMLText(raw []byte) string {
	doc, err := html.Parse(bytes.NewReader(raw))
	if err != nil {
		return string(raw)
	}
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch strings.ToLower(n.Data) {
			case "script", "style", "noscript", "svg":
				return
			}
		}
		if n.Type == html.TextNode {
			txt := strings.TrimSpace(n.Data)
			if txt != "" {
				sb.WriteString(txt)
				sb.WriteByte(' ')
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return sb.String()
}

func looksLikeHTML(s string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(trimmed, "<!doctype html") || strings.HasPrefix(trimmed, "<html")
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
