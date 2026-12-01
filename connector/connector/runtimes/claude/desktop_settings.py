from __future__ import annotations

import json
import os
import re
import sys
from collections import Counter
from dataclasses import dataclass, replace
from pathlib import Path
from typing import Any

from connector.runtime_protocol import RuntimeModelCatalog, RuntimeModelItem, RuntimePermissionCatalog, RuntimePermissionItem
from connector.runtimes.claude.domain.models import claude_model_catalog, claude_reasoning_items
from connector.runtimes.claude.domain.permissions import claude_permission_catalog
from connector.server.protocol import protocol_selection_id
from connector.server.runtime_rpc_payloads import model_catalog_payload, permission_catalog_payload


SESSION_ID = re.compile(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}")
DESKTOP_SOURCE = "claude.desktop"
EDITABLE_EFFORTS = ("low", "medium", "high", "xhigh", "max")


def desktop_metadata_files() -> tuple[Path, ...]:
    app_data = os.environ.get("LOCALAPPDATA")
    if sys.platform != "win32" or not app_data:
        return ()
    root = Path(app_data) / "Claude-3p" / "claude-code-sessions"
    return tuple(root.glob("*/*/local_*.json"))


def read_metadata(path: Path) -> dict[str, Any]:
    try:
        value = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {}
    return value if isinstance(value, dict) else {}


def setting_text(value: Any) -> str | None:
    if isinstance(value, str) and 0 < len(value) <= 256 and value.isprintable():
        return value.strip() or None
    return None


@dataclass(frozen=True, slots=True)
class DesktopSettings:
    model: str | None
    effort: str | None
    permission: str | None

    @classmethod
    def from_metadata(cls, metadata: dict[str, Any]) -> DesktopSettings:
        return cls(
            setting_text(metadata.get("model")),
            setting_text(metadata.get("effort")),
            setting_text(metadata.get("permissionMode")),
        )

    def state_fields(
        self, revision: int, choices: DesktopChoices | None = None,
    ) -> tuple[dict[str, str], dict[str, Any]]:
        selections: dict[str, str] = {}
        catalogs: dict[str, Any] = {}
        if self.model:
            models = claude_model_catalog(revision=revision).models
            item = next((model for model in models if model.id == self.model), None)
            selection_id = protocol_selection_id("claude", "model", {"model_id": self.model})
            if item is None:
                item = RuntimeModelItem(id=self.model, title=self.model, selection_id=selection_id)
            if self.effort and self.effort != "default":
                effort, = claude_reasoning_items(self.model, (self.effort,))
                item = replace(item, reasoning_items=(effort,))
                selection_id = effort.selection_id
            else:
                item = replace(item, reasoning_items=())
            selections["model"] = selection_id
            catalogs["model"] = model_catalog_payload(RuntimeModelCatalog("claude", revision, (item,)))
        if self.permission:
            permissions = claude_permission_catalog(revision=revision).permissions
            permission = next((item for item in permissions if item.id == self.permission), None)
            if permission is None:
                permission = RuntimePermissionItem(
                    id=self.permission, title=self.permission,
                    selection_id=protocol_selection_id("claude", "permission", {"permission_id": self.permission}),
                )
            selections["permission"] = permission.selection_id
            catalogs["permission"] = permission_catalog_payload(RuntimePermissionCatalog("claude", revision, (permission,)))
        if choices is not None:
            choices.project(self, revision, selections, catalogs)
        return selections, catalogs


def menu_names(data: Any) -> tuple[tuple[str, ...], str | None]:
    if not isinstance(data, list) or len(data) > 100:
        return (), None
    names: list[str] = []
    selected: list[str] = []
    for entry in data:
        if not isinstance(entry, dict) or not (name := setting_text(entry.get("name"))):
            continue
        names.append(name)
        if entry.get("selected") is True:
            selected.append(name)
    unique = tuple(name for name, count in Counter(names).items() if count == 1)
    return unique, selected[0] if len(selected) == 1 and selected[0] in unique else None


def option_label(name: str, position: int) -> str:
    return name.removesuffix(f" {position}")


def model_menu_id(name: str, effort: str | None = None) -> str:
    identity = {"desktop_item": name}
    if effort:
        identity["effort_id"] = effort
    return protocol_selection_id("claude", "model", identity)


@dataclass(frozen=True, slots=True)
class DesktopChoices:
    models: tuple[str, ...]
    selected_model: str | None
    observed_model: str | None
    permissions: tuple[str, ...]
    effort_max: int | None

    @classmethod
    def from_menu(cls, data: dict[str, Any], settings: DesktopSettings) -> DesktopChoices:
        models, selected = menu_names(data.get("model"))
        permissions, _ = menu_names(data.get("permission"))
        effort = data.get("effort")
        maximum = effort[0].get("max") if isinstance(effort, list) and effort and isinstance(effort[0], dict) else None
        return cls(models, selected, settings.model, permissions,
                   maximum if type(maximum) is int and 0 <= maximum < len(EDITABLE_EFFORTS) else None)

    @property
    def efforts(self) -> tuple[str, ...]:
        return EDITABLE_EFFORTS[:self.effort_max + 1] if self.effort_max is not None else ()

    def permission_options(self, revision: int) -> dict[str, RuntimePermissionItem]:
        modes = {item.title: item for item in claude_permission_catalog(revision=revision).permissions}
        return {
            name: modes[label] for index, name in enumerate(self.permissions, 1)
            if (label := option_label(name, index)) in modes
        }

    def project(
        self, settings: DesktopSettings, revision: int,
        selections: dict[str, str], catalogs: dict[str, Any],
    ) -> None:
        if self.models:
            current = self.selected_model if settings.model == self.observed_model else None
            labels = [option_label(name, index) for index, name in enumerate(self.models, 1)]
            counts = Counter(labels)
            items = []
            for index, (name, label) in enumerate(zip(self.models, labels), 1):
                title = f"{label} · #{index}" if counts[label] > 1 else label
                efforts = self.efforts if name == current else ()
                if name == current and settings.effort and settings.effort not in efforts:
                    efforts = (*efforts, settings.effort)
                reasoning = tuple(
                    replace(item, selection_id=model_menu_id(name, item.id))
                    for item in claude_reasoning_items(name, efforts)
                )
                items.append(RuntimeModelItem(
                    id=name, title=title, selection_id=model_menu_id(name), reasoning_items=reasoning,
                ))
            payload = model_catalog_payload(RuntimeModelCatalog("claude", revision, tuple(items)))
            if current is not None:
                selections["model"] = model_menu_id(current, settings.effort)
            elif "model" in catalogs:
                payload["models"] += catalogs["model"]["models"]
            catalogs["model"] = payload
        permissions = tuple(self.permission_options(revision).values())
        if permissions:
            payload = permission_catalog_payload(RuntimePermissionCatalog("claude", revision, permissions))
            if selections.get("permission") not in {item.selection_id for item in permissions} and "permission" in catalogs:
                payload["permissions"] += catalogs["permission"]["permissions"]
            catalogs["permission"] = payload


def read_desktop_settings() -> dict[str, DesktopSettings]:
    settings: dict[str, DesktopSettings] = {}
    duplicates: set[str] = set()
    for path in desktop_metadata_files():
        metadata = read_metadata(path)
        local_id = metadata.get("sessionId")
        external_id = metadata.get("cliSessionId")
        if (
            local_id != path.stem or not SESSION_ID.fullmatch(path.stem.removeprefix("local_"))
            or not isinstance(external_id, str) or not SESSION_ID.fullmatch(external_id)
        ):
            continue
        if external_id in settings:
            duplicates.add(external_id)
        settings[external_id] = DesktopSettings.from_metadata(metadata)
    return {key: value for key, value in settings.items() if key not in duplicates}
