# ocdi-mail-relay

A small SMTP relay that sends mail through Microsoft Graph. Apps that only speak SMTP (Keycloak, most frameworks) hand their mail to the relay; the relay sends it as one fixed Microsoft 365 mailbox with `POST /users/{mailbox}/sendMail`. Apps never see a Microsoft secret, and the mailbox needs no SMTP AUTH.

Python ([aiosmtpd](https://github.com/aio-libs/aiosmtpd) and [httpx](https://www.python-httpx.org/)) on a distroless image, about 30 MB of memory, no state, no queue, no volume. Built for the OCDI platform of KdG, usable anywhere.

## How it works
1. An app connects over SMTP and logs in with its own username and password (`AUTH PLAIN`).
2. The relay checks the client IP, the login, the sender (envelope and `From` header must be the mailbox) and the per-user rate limit.
3. It sends the message unchanged as MIME through Graph, with an app-only token (client credentials, cached). Recipients only in the SMTP envelope are added as `Bcc`; a header recipient that is not in the envelope is refused.
4. Graph accepts (202): the app gets `250`. Graph is busy or down (429, 5xx): `451`, the app may retry. Graph refuses (other 4xx): `554`.

There is no queue: the SMTP answer is the Graph answer, so nothing is lost silently when the relay restarts.

## Microsoft 365 setup
- An app registration with a client secret. It needs **no** Graph API permission and no admin consent.
- A mailbox to send from (a shared mailbox is fine).
- The right to send, in Exchange Online: **RBAC for Applications**, role *Application Mail.Send* for the app's service principal, scoped to a mail-enabled security group that holds the sending mailbox(es). The app can then send only as members of that group; another sender later is one group membership.
- Alternative: Graph `Mail.Send` (Application) with admin consent, plus an Application Access Policy. Without the policy the app can send as any user, so prefer RBAC for Applications.

## Configuration
Environment variables:

| Variable | Default | |
|---|---|---|
| `TENANT_ID` | | Entra tenant ID |
| `CLIENT_ID` | | app (client) ID |
| `CLIENT_SECRET` or `CLIENT_SECRET_FILE` | | client secret, or a file holding it |
| `MAILBOX` | | the mailbox all mail goes out as |
| `SMTP_USER_<NAME>` | | one per client app: password for SMTP user `<name>` (lowercase), at least 16 characters |
| `ALLOWED_NETS` | any | comma-separated IPs or CIDRs that may connect; other clients get `554` before the greeting |
| `LISTEN` | `:2525` | SMTP address |
| `MAX_MESSAGE_BYTES` | `3000000` | largest message (Graph takes at most 4 MB of base64) |
| `MAX_RECIPIENTS` | `50` | per message |
| `RATE_PER_MINUTE` | `60` | messages per SMTP user per minute |

A secret that still reads `[[...]]` (an unset Komodo variable) makes the relay log `waiting` and do nothing until it is stopped, instead of restarting in a loop.

## Security
- No TLS on the SMTP side: run it only on a private network and set `ALLOWED_NETS`. Passwords cross that network in plain text.
- Every app gets its own SMTP user, so one app can be cut off without touching the others.
- Only the configured mailbox can send; the relay never sends as anyone else.
- Runs as a non-root user without a shell; the image has no package manager. Two runtime dependencies, both pure Python.
- Logs per message: user, number of recipients, size, result. No addresses, no content.

## Run
Production on the OCDI platform: [`deploy/komodo/app.prod.yaml`](deploy/komodo/app.prod.yaml) (read-only, no capabilities, 64 MB, private IP only). Every push to `main` builds `ghcr.io/kdg-ocdi/ocdi-mail-relay:latest` (and `:<commit>`) ([image.yml](.github/workflows/image.yml)); an OCDI admin deploys it by hand in Komodo. Logs are JSON on stdout.

In the app: host and port of the relay, no encryption, authentication on, its own username and password, from address = `MAILBOX`.

## Develop
Needs Docker and [uv](https://docs.astral.sh/uv/).
```bash
cp .env.example .env
docker compose up                     # relay on localhost:2525, code from src/ (restart to reload)
uv sync && uv run pytest              # tests with a fake Graph, no Microsoft account needed
uv run ruff format . && uv run ruff check . && uv run mypy src tests
```
Send a test mail to the local relay:
```bash
uv run python -c 'import smtplib; c = smtplib.SMTP("localhost", 2525); c.login("dev", "dev-password-not-secret"); c.sendmail("noreply@example.com", ["you@example.com"], "From: noreply@example.com\r\nTo: you@example.com\r\nSubject: test\r\n\r\nhello\r\n")'
```
With the placeholder values in `.env.example` the relay answers `554` (Entra refuses the token); fill in a test app to send for real.

CI ([ci.yml](.github/workflows/ci.yml)) runs Ruff, mypy strict, pytest, pip-audit and an image build on every pull request and push.

## License
MIT
