#!/usr/bin/env bash
# Mints a fresh GitHub Copilot IDE session token using host Pi's OAuth refresh
# token (~/.pi/agent/auth.json) and updates the OpenShell `copilot-inference`
# provider credential (`COPILOT_GITHUB_TOKEN`).
set -euo pipefail

auth_file="${PI_AUTH_FILE:-$HOME/.pi/agent/auth.json}"
provider="${OPENSHELL_COPILOT_PROVIDER:-copilot-inference}"
credential_key="${OPENSHELL_COPILOT_CREDENTIAL_KEY:-COPILOT_GITHUB_TOKEN}"
timeout_secs="${OPENSHELL_COPILOT_WAIT_TIMEOUT:-30}"

if [[ ! -r "$auth_file" ]]; then
	echo "Cannot read Pi auth file: $auth_file" >&2
	exit 1
fi

if ! command -v python3 >/dev/null; then
	echo "python3 is required" >&2
	exit 1
fi

if ! command -v openshell >/dev/null; then
	echo "openshell is required" >&2
	exit 1
fi

# Exchange the long-lived GitHub OAuth refresh token for a short-lived Copilot
# session token without exposing secrets in process arguments.
{
	IFS= read -r token
	IFS= read -r expires_ms
	IFS= read -r expires_iso
} < <(python3 - "$auth_file" <<'PY'
import datetime
import json
import sys
import urllib.error
import urllib.request

auth_file = sys.argv[1]
with open(auth_file, encoding="utf-8") as fh:
    auth = json.load(fh)

copilot = auth.get("github-copilot")
if not isinstance(copilot, dict) or not copilot.get("refresh"):
    sys.exit(f"Missing github-copilot.refresh in {auth_file}")

domain = copilot.get("enterpriseUrl") or "github.com"
domain = domain.strip()
if "://" in domain:
    domain = urllib.request.urlparse(domain).hostname or "github.com"
token_url = f"https://api.{domain}/copilot_internal/v2/token"

req = urllib.request.Request(
    token_url,
    headers={
        "Accept": "application/json",
        "Authorization": f"Bearer {copilot['refresh']}",
        "User-Agent": "GitHubCopilotChat/0.35.0",
        "Editor-Version": "vscode/1.107.0",
        "Editor-Plugin-Version": "copilot-chat/0.35.0",
        "Copilot-Integration-Id": "vscode-chat",
    },
)

try:
    with urllib.request.urlopen(req, timeout=15) as resp:
        data = json.load(resp)
except urllib.error.HTTPError as err:
    body = err.read().decode("utf-8", errors="replace").strip()
    sys.exit(f"Copilot token exchange failed (HTTP {err.code}): {body}")
except Exception as err:
    sys.exit(f"Copilot token exchange failed: {err}")

token = data.get("token")
expires_at = data.get("expires_at")
if not isinstance(token, str) or not token or not isinstance(expires_at, (int, float)):
    sys.exit("Copilot token response is missing token or expires_at")

expires_s = int(expires_at)
expires_ms = expires_s * 1000
expires_iso = datetime.datetime.fromtimestamp(expires_s, datetime.timezone.utc).strftime(
    "%Y-%m-%dT%H:%M:%SZ"
)
print(token)
print(expires_ms)
print(expires_iso)
PY
)

if [[ -z "$token" || -z "$expires_ms" ]]; then
	echo "Failed to obtain Copilot token" >&2
	exit 1
fi

env "$credential_key=$token" openshell provider update "$provider" \
	--credential "$credential_key" \
	--credential-expires-at "${credential_key}=${expires_ms}" \
	--wait \
	--timeout "$timeout_secs" >/dev/null

echo "Updated OpenShell provider $provider ($credential_key), expires $expires_iso"
