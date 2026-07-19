"""Tests for tui_gateway startup-skill resolution.

New TUI/desktop sessions preload the union of explicit HERMES_TUI_SKILLS
and the profile's default preloaded skills (``skills.preload`` in the
session's config) — see ``_resolve_startup_skills``.
"""

from __future__ import annotations

import pytest


@pytest.fixture()
def resolve(monkeypatch):
    from tui_gateway.server import _resolve_startup_skills

    monkeypatch.delenv("HERMES_TUI_SKILLS", raising=False)
    monkeypatch.delenv("HERMES_IGNORE_RULES", raising=False)
    return _resolve_startup_skills


def test_config_preload_only(resolve):
    skills, explicit = resolve({"skills": {"preload": ["a", "b"]}})
    assert skills == ["a", "b"]
    assert explicit == set()


def test_env_skills_come_first_and_dedupe_config(resolve, monkeypatch):
    monkeypatch.setenv("HERMES_TUI_SKILLS", "explicit,a")
    skills, explicit = resolve({"skills": {"preload": ["a", "b"]}})
    assert skills == ["explicit", "a", "b"]
    assert explicit == {"explicit", "a"}


def test_ignore_rules_skips_config_preload(resolve, monkeypatch):
    monkeypatch.setenv("HERMES_IGNORE_RULES", "1")
    monkeypatch.setenv("HERMES_TUI_SKILLS", "explicit")
    skills, explicit = resolve({"skills": {"preload": ["a"]}})
    assert skills == ["explicit"]
    assert explicit == {"explicit"}


def test_empty_everything(resolve):
    skills, explicit = resolve({})
    assert skills == []
    assert explicit == set()
