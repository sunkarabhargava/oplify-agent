# oplify-agent

Lightweight, \$0/month personal AI agent designed for an OCI Always Free `VM.Standard.E2.1.Micro` (1 OCPU, 1 GB RAM).

## Architecture Highlights
- **Single Static Binary:** Pure Go (`CGO_ENABLED=0`) using `modernc.org/sqlite` (WAL mode + FTS5 + `busy_timeout=5000` + `SetMaxOpenConns(1)`).
- **Memory Guardrails:** `GOMEMLIMIT=350MiB` paired with `systemd` `MemoryMax=450M` and 2 GB swap.
- **Zero Open HTTP Ports:** Uses Telegram long polling (`getUpdates`) with persisted offset in SQLite and strict `TELEGRAM_ALLOWED_USERS` allowlisting.
- **Free-Model Router:** OpenAI-compatible client supporting Gemini, Groq, and OpenRouter with `429`/error cooldowns. Pins one provider per multi-step tool loop to avoid cross-provider tool-call schema mismatches.
- **SSRF-Safe Tools:**
  - `fetch_url`: DNS-validated outbound HTTP client blocking loopback, RFC1918, CGNAT, and cloud metadata (`169.254.169.254`), capped at 2 MB with HTML text extraction.
  - `web_search`: Uses Tavily or Brave Search API keys.
  - `memory_save` / `memory_search`: Core `profile` facts + FTS5 searchable `note` memories.
  - `schedule_job`: One-off reminders and recurring intervals with misfire-window protection.

## Local Development
```bash
cp .env.example .env
# Fill in TELEGRAM_BOT_TOKEN, TELEGRAM_ALLOWED_USERS, and at least one LLM key
go test ./...
go run ./cmd/agent
```

## Cross-Compile & Deploy to OCI (`linux/amd64`)
```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o oplify-agent ./cmd/agent
```
On the VM (`ubuntu`):
1. Run `bash deploy/setup-vm.sh` once to add the 2 GB swap file and `/opt/oplify-agent`.
2. Copy `.env` to `/opt/oplify-agent/.env` (`chmod 600 /opt/oplify-agent/.env`).
3. Upload `oplify-agent` to `/opt/oplify-agent/oplify-agent` and enable `deploy/oplify-agent.service`.

## Telegram Commands
- `/start`, `/help` — Show available commands
- `/status` — Show LLM provider health & cooldowns
- `/jobs` — List active scheduled jobs
- `/clear` — Clear recent message history (keeps memories and schedules)
