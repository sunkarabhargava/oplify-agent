# oplify-agent

Lightweight, \$0/month personal AI agent designed for an OCI Always Free `VM.Standard.E2.1.Micro` (1 OCPU, 1 GB RAM).

## Architecture Highlights
- **Single Static Binary:** Pure Go (`CGO_ENABLED=0`) using `modernc.org/sqlite` (WAL mode + FTS5 + `busy_timeout=5000` + `SetMaxOpenConns(1)`).
- **Memory & Security Guardrails:** `GOMEMLIMIT=350MiB` paired with `systemd` `MemoryMax=450M`, `UMask=0077`, `NoNewPrivileges=true`, and 2 GB swap.
- **Zero Open HTTP Ports:** Uses Telegram long polling (`getUpdates`) with persisted offset in SQLite and strict `TELEGRAM_ALLOWED_USERS` allowlisting.
- **Dynamic Free-Model Router:** OpenAI-compatible client supporting Gemini, Groq, NVIDIA NIM, Cloudflare Workers AI, and OpenRouter with `429`/`5xx` cooldowns, `502`/`503`/`504` retries, and rule-based `fast` vs. `reasoning` tier selection (`/deep` / `/fast`).
- **Tools:**
  - `fetch_url`: DNS-validated outbound HTTP client blocking loopback, RFC1918, CGNAT, and cloud metadata (`169.254.169.254`), capped at 2 MB with HTML text extraction.
  - `web_search`: Uses Tavily or Brave Search API keys.
  - `memory_save` / `memory_search`: Core `profile` facts + FTS5 searchable `note` memories.
  - `schedule_job`: One-off reminders and recurring intervals with misfire-window protection.
  - `email_send`: Outbound-only email alerts/digests to an allowlisted `EMAIL_TO` via Resend HTTPS API or SMTP.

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
4. Optional daily SQLite snapshot timer: install `deploy/backup-db.sh`, `deploy/oplify-backup.service`, and `deploy/oplify-backup.timer`; pull off-VM copies via `./deploy/pull-backup.sh`.

## Telegram Commands
- `/start`, `/help` — Show available commands
- `/deep <prompt>` — Force strongest reasoning model
- `/fast <prompt>` — Force fast lightweight model
- `/status` — Show LLM provider health & cooldowns
- `/jobs` — List active scheduled jobs
- `/clear` — Clear recent message history (keeps memories and schedules)
