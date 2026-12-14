from __future__ import annotations

import asyncio
import json
from collections.abc import Awaitable, Callable
from dataclasses import dataclass
from functools import lru_cache
from pathlib import Path
from typing import Any

from connector.runtime_protocol import (
    RuntimeConfig,
    RuntimeModelCatalog,
    RuntimePermissionCatalog,
)
from connector.runtimes.catalog_revisions import runtime_catalog_revision
from connector.runtimes.codex.domain.catalogs import (
    codex_permission_catalog_items,
    model_catalog_from_codex_items,
    permission_catalog_from_codex_items,
)
from connector.runtimes.codex.sdk.runtime_client import CodexModelListResult
from connector.runtimes.custom_models import custom_model_items
from connector.runtimes.runtime_model import (
    mark_runtime_model,
    runtime_model_from_config,
)

EnsureStarted = Callable[[], Awaitable[None]]
GetModelListResult = Callable[[], Awaitable[CodexModelListResult | None]]
CODEX_MODEL_CATALOG_STATIC_REVISION = 4
CODEX_PERMISSION_CATALOG_STATIC_REVISION = 1


def _desktop_models(home: str) -> tuple[dict[str, Any], ...]:
    # A newer Desktop can advertise models unknown to the SDK's bundled CLI.
    # Keep the source scoped to this runtime. Never forward prompts or raw cache.
    path = Path(home) / "models_cache.json"
    try:
        stat = path.stat()
        return _read_cache(path, stat.st_mtime_ns, stat.st_size)
    except (OSError, ValueError, RecursionError):
        return ()


@lru_cache(maxsize=8)
def _read_cache(path: Path, mtime: int, size: int) -> tuple[dict[str, Any], ...]:
    if size > 8 * 1024 * 1024:
        return ()
    with path.open("rb") as file:
        data = json.loads(file.read(size + 1))
    models = data.get("models") if isinstance(data, dict) else None
    if not isinstance(models, list):
        return ()
    result = []
    for item in models:
        if not isinstance(item, dict) or item.get("visibility") != "list":
            continue
        slug = item.get("slug")
        if not isinstance(slug, str) or not slug.strip() or len(slug) > 256:
            continue
        levels = item.get("supported_reasoning_levels", [])
        if not isinstance(levels, list):
            continue
        efforts = dict.fromkeys(
            level["effort"]
            for level in levels
            if isinstance(level, dict)
            and isinstance(level.get("effort"), str)
            and 0 < len(level["effort"]) <= 128
        )
        name = item.get("display_name")
        result.append(
            {
                "id": slug,
                "displayName": name[:128] if isinstance(name, str) else slug,
                "supportedReasoningEfforts": [
                    {"reasoningEffort": effort} for effort in efforts
                ],
                "source": "codex.models_cache",
            }
        )
    return tuple(result)


@dataclass(slots=True)
class CodexCatalogReader:
    config: RuntimeConfig
    ensure_started: EnsureStarted
    get_model_list_result: GetModelListResult

    async def list_model_catalog(
        self,
        query: str | None = None,
        limit: int = 100,
    ) -> RuntimeModelCatalog:
        await self.ensure_started()
        model_list_result = await self.get_model_list_result()
        revision = runtime_catalog_revision(
            self.config.revision,
            CODEX_MODEL_CATALOG_STATIC_REVISION,
        )
        catalog = model_catalog_from_codex_items(
            list(model_list_result.models) if model_list_result is not None else [],
            revision=revision,
        )
        catalog = RuntimeModelCatalog(
            runtime=catalog.runtime,
            revision=revision,
            models=(
                *catalog.models,
                *custom_model_items(
                    "codex",
                    self.config.values.get("customModels"),
                    existing_model_ids={model.id for model in catalog.models},
                ),
            ),
        )
        home = self.config.values.get("codexHome")
        if (
            isinstance(home, str)
            and home
            and not self.config.values.get("modelGateway")
        ):
            extras = await asyncio.to_thread(_desktop_models, home)
            known = {model.id for model in catalog.models}
            additional = []
            for item in extras:
                if item["id"] not in known:
                    additional.append(item)
                    known.add(item["id"])
            if additional:
                supplement = model_catalog_from_codex_items(
                    additional, revision=revision
                )
                catalog = RuntimeModelCatalog(
                    runtime=catalog.runtime,
                    revision=revision,
                    models=(*catalog.models, *supplement.models),
                )
        catalog = mark_runtime_model(
            catalog, runtime_model_from_config(self.config.values)
        )
        if query:
            lowered = query.casefold()
            models = tuple(
                model
                for model in catalog.models
                if lowered in model.id.casefold() or lowered in model.title.casefold()
            )
        else:
            models = catalog.models
        return RuntimeModelCatalog(
            runtime=catalog.runtime,
            revision=catalog.revision,
            models=models[:limit],
        )

    async def list_permission_catalog(
        self,
        query: str | None = None,
        limit: int = 100,
    ) -> RuntimePermissionCatalog:
        revision = runtime_catalog_revision(
            self.config.revision,
            CODEX_PERMISSION_CATALOG_STATIC_REVISION,
        )
        permissions = permission_catalog_from_codex_items(
            codex_permission_catalog_items(),
            revision=revision,
        ).permissions
        if query:
            lowered = query.casefold()
            permissions = tuple(
                item
                for item in permissions
                if lowered in item.id.casefold() or lowered in item.title.casefold()
            )
        return RuntimePermissionCatalog(
            runtime="codex",
            revision=revision,
            permissions=permissions[:limit],
        )
