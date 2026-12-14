"""Start the WSL engine with the existing local provider configuration."""
import json
import os
from pathlib import Path
import sys

root = Path(__file__).resolve().parent
config = json.loads((root / "host.json").read_text(encoding="utf-8-sig"))
os.environ.update(
    AP_HOME=config["ap_home"],
    AP_MCP_PREFIX=config.get("mcp_prefix", ""),
    AGENT_PLATFORM_API_KEY=(root / "secrets/api").read_text().strip(),
)
settings = root.parents[3] / ".claude/settings.json"
if settings.is_file():
    values = json.loads(settings.read_text(encoding="utf-8-sig")).get("env", {})
    for key in ("ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"):
        if values.get(key):
            os.environ[key] = values[key]
sys.path.insert(0, config["ap_source"])
import uvicorn
from agent_platform.paths import home
from agent_platform.web.app import create_app

uvicorn.run(create_app(home(), 38012), host="127.0.0.1", port=38012,
            access_log=False, timeout_graceful_shutdown=5)
