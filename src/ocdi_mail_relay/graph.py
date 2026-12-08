"""Microsoft Graph client: app-only token (client credentials) and sendMail with a MIME body."""

import asyncio
import base64
import json
import time
from urllib.parse import quote

import httpx

from .config import Config


class SendError(Exception):
    """A failed send. Temporary errors get an SMTP 4xx answer, so the client may try again."""

    def __init__(self, message: str, *, status: int = 0, temporary: bool) -> None:
        super().__init__(f"graph: HTTP {status}: {message}")
        self.status = status
        self.temporary = temporary


class GraphClient:
    def __init__(self, cfg: Config, http: httpx.AsyncClient | None = None) -> None:
        self._cfg = cfg
        self._http = http or httpx.AsyncClient(timeout=30)
        self._lock = asyncio.Lock()
        self._token = ""
        self._expiry = 0.0

    async def aclose(self) -> None:
        await self._http.aclose()

    async def _access_token(self) -> str:
        async with self._lock:
            if self._token and time.monotonic() < self._expiry:
                return self._token
            data = {
                "grant_type": "client_credentials",
                "client_id": self._cfg.client_id,
                "client_secret": self._cfg.client_secret,
                "scope": "https://graph.microsoft.com/.default",
            }
            try:
                resp = await self._http.post(self._cfg.token_url, data=data)
            except httpx.HTTPError as e:
                raise SendError(f"token request: {e}", temporary=True) from e
            if resp.status_code != 200:
                raise SendError(
                    "token request: " + error_text(resp.content),
                    status=resp.status_code,
                    temporary=resp.status_code >= 500,
                )
            try:
                body = resp.json()
                token, expires_in = str(body["access_token"]), int(body.get("expires_in", 3600))
            except (ValueError, KeyError, TypeError):
                raise SendError("token response without access_token", status=200, temporary=True) from None
            # Refresh five minutes before the token expires.
            self._token, self._expiry = token, time.monotonic() + expires_in - 300
            return token

    def _drop_token(self) -> None:
        self._token = ""

    async def send(self, mime: bytes) -> None:
        """Post the raw MIME message to /users/{mailbox}/sendMail. Graph answers 202 when it accepts it."""
        url = f"{self._cfg.graph_url}/users/{quote(self._cfg.mailbox, safe='@')}/sendMail"
        body = base64.b64encode(mime)
        for attempt in range(2):
            token = await self._access_token()
            try:
                resp = await self._http.post(
                    url,
                    content=body,
                    headers={"Authorization": f"Bearer {token}", "Content-Type": "text/plain"},
                )
            except httpx.HTTPError as e:
                raise SendError(str(e), temporary=True) from e
            if resp.status_code == 202:
                return
            if resp.status_code == 401 and attempt == 0:
                self._drop_token()  # expired or revoked: fetch a new token once
                continue
            temporary = resp.status_code == 429 or resp.status_code >= 500
            raise SendError(error_text(resp.content), status=resp.status_code, temporary=temporary)
        raise SendError("unauthorized after new token", status=401, temporary=True)


def error_text(body: bytes) -> str:
    """A short message out of an Entra or Graph JSON error."""
    try:
        data = json.loads(body)
    except ValueError:
        data = None
    if isinstance(data, dict):
        if isinstance(desc := data.get("error_description"), str) and desc:
            return _first_line(desc)
        err = data.get("error")
        if isinstance(err, dict) and err.get("code"):
            return f"{err['code']}: {_first_line(str(err.get('message', '')))}"
    return _first_line(body.decode(errors="replace").strip())


def _first_line(text: str) -> str:
    return text.split("\n", 1)[0][:200]
