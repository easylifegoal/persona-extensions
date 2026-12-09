#!/usr/bin/env python3
"""Tests for catalog-l10n.json validation and embedding into generated catalog entries."""
import json
import pathlib
import sys
import tempfile
import unittest

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import catalog
import catalog_l10n
import manifest as manifests


def package():
    return {"url": "oci:ghcr.io/nwverse/persona-extensions/demo@sha256:" + "a" * 64,
            "sha256": "a" * 64, "size": 123}


def plain_body():
    return {"market_version": 1, "name": "Synthetic market", "description": "fixture",
            "signing_key": catalog.APPROVED_PUBLIC_KEY,
            "extensions": [{
                "tags": ["demo"], "icon": "assets/icon.png",
                "manifest": {"manifest_version": 1, "id": "demo", "name": "Demo", "version": "1.0.0"},
                "packages": [package()],
            }]}


class RealRegistryTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.registry = catalog_l10n.load_registry()
        _, market = catalog.verified()
        cls.catalog_ids = [entry["manifest"]["id"] for entry in market["extensions"]]

    def test_registry_covers_source_and_signed_catalog_union(self):
        self.assertGreaterEqual(len(self.catalog_ids), 100)
        # The union rule allows the registry to hold ids present on either side (a deleted source id can
        # still be in the signed catalog; a merged new source can await cataloging).
        catalog_l10n.check_union(self.registry, manifests.ids(), self.catalog_ids)

    def test_every_translation_meets_the_hub_contract(self):
        # load_registry already enforces the ParseTranslation limits; assert the content shape too.
        for extension_id, translations in self.registry.items():
            self.assertEqual(set(translations), {"en", "ja"}, extension_id)
            for lang, text in translations.items():
                self.assertTrue(text["name"].strip(), (extension_id, lang))
                self.assertTrue(text["description"].strip(), (extension_id, lang))
                self.assertLessEqual(len(text["name"].strip()), catalog_l10n.NAME_MOST, (extension_id, lang))
                self.assertLessEqual(len(text["description"]), catalog_l10n.TEXT_MOST, (extension_id, lang))
                # Marketplace copy stays short: names are product names, descriptions one or two sentences.
                self.assertLessEqual(len(text["description"]), 600, (extension_id, lang, text["description"]))


class CoverageUnionTests(unittest.TestCase):
    @staticmethod
    def entry(name="Keep", desc="Short copy."):
        return {"en": {"name": name, "description": desc},
                "ja": {"name": name, "description": "短い説明。"}}

    def test_deleted_source_id_still_in_signed_catalog_is_allowed_and_required(self):
        # A source id deleted in a removal PR can still be listed by the signed catalog during the
        # transition until the next catalog-update PR drops it.
        registry = {"keep": self.entry(), "gone": self.entry(name="Gone")}
        self.assertTrue(catalog_l10n.check_union(registry, ["keep"], ["keep", "gone"]))

    def test_new_source_id_not_yet_cataloged_is_allowed_and_required(self):
        registry = {"keep": self.entry(), "new": self.entry(name="New")}
        self.assertTrue(catalog_l10n.check_union(registry, ["keep", "new"], ["keep"]))

    def test_missing_union_id_fails(self):
        registry = {"keep": self.entry()}
        with self.assertRaisesRegex(catalog_l10n.L10nError, "missing catalog l10n for: gone"):
            catalog_l10n.check_union(registry, ["keep"], ["keep", "gone"])

    def test_id_outside_both_sets_is_rejected(self):
        registry = {"keep": self.entry(), "rogue": self.entry(name="Rogue")}
        with self.assertRaisesRegex(catalog_l10n.L10nError, "outside the source tree and signed catalog"):
            catalog_l10n.check_union(registry, ["keep"], ["keep"])


class DiffTests(unittest.TestCase):
    @staticmethod
    def registry(eid="demo"):
        return {eid: {"en": {"name": "Demo EN", "description": "English short copy."},
                      "ja": {"name": "デモ", "description": "日本語の短い説明。"}}}

    def test_plain_entry_drifts_until_applied(self):
        body = plain_body()
        registry = self.registry()
        self.assertEqual(catalog_l10n.catalog_diff_ids(registry, body), ["demo"])
        catalog_l10n.apply(body, registry)
        self.assertEqual(catalog_l10n.catalog_diff_ids(registry, body), [])

    def test_fallback_entry_compares_current_release_slot(self):
        body = plain_body()
        body["extensions"][0]["releases"] = [{
            "manifest": {"manifest_version": 1, "id": "demo", "name": "Demo", "version": "2.0.0",
                         "engines": {"persona": ">=202601010000"}},
            "packages": [package()],
        }]
        registry = self.registry()
        self.assertEqual(catalog_l10n.catalog_diff_ids(registry, body), ["demo"])
        catalog_l10n.apply(body, registry)
        self.assertEqual(catalog_l10n.catalog_diff_ids(registry, body), [])
        # The retained baseline top-level release must not gain registry text.
        self.assertNotIn("l10n", body["extensions"][0])
        self.assertEqual(body["extensions"][0]["releases"][0]["l10n"], registry["demo"])


class ApplyTests(unittest.TestCase):
    def setUp(self):
        self.registry = {"demo": {"en": {"name": "Demo EN", "description": "English short copy."},
                                 "ja": {"name": "デモ", "description": "日本語の短い説明。"}}}

    def test_plain_entry_gets_top_level_l10n_and_validates(self):
        body = plain_body()
        applied = catalog_l10n.apply(body, self.registry)
        self.assertEqual(applied, ["demo"])
        entry = body["extensions"][0]
        self.assertEqual(entry["l10n"], self.registry["demo"])
        catalog.validate_payload(body)

    def test_fallback_entry_gets_current_release_l10n_only(self):
        body = plain_body()
        entry = body["extensions"][0]
        entry["releases"] = [{
            "manifest": {"manifest_version": 1, "id": "demo", "name": "Demo", "version": "2.0.0",
                         "engines": {"persona": ">=202601010000"}},
            "packages": [package()],
        }]
        catalog_l10n.apply(body, self.registry)
        self.assertNotIn("l10n", entry)  # the retained baseline stays verbatim from the signed predecessor
        self.assertEqual(entry["releases"][0]["l10n"], self.registry["demo"])
        catalog.validate_payload(body)

    def test_unknown_ids_are_skipped_for_partial_fixtures(self):
        body = plain_body()
        self.assertEqual(catalog_l10n.apply(body, {"other": self.registry["demo"]}), [])
        self.assertNotIn("l10n", body["extensions"][0])


class RegistryParsingTests(unittest.TestCase):
    def write_registry(self, payload):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        path = pathlib.Path(directory.name) / "catalog-l10n.json"
        if isinstance(payload, str):
            path.write_text(payload, encoding="utf-8")
        else:
            path.write_text(json.dumps(payload, ensure_ascii=False), encoding="utf-8")
        return path

    def test_duplicate_json_keys_fail(self):
        path = self.write_registry('{"demo": {"en": {"name": "A", "description": "B"}, '
                                   '"ja": {"name": "あ", "description": "い"}}, '
                                   '"demo": {"en": {"name": "C", "description": "D"}, '
                                   '"ja": {"name": "う", "description": "え"}}}')
        with self.assertRaises(catalog_l10n.L10nError):
            catalog_l10n.load_registry(path)

    def test_missing_language_and_long_name_fail(self):
        path = self.write_registry({"demo": {"en": {"name": "Demo", "description": "x"}}})
        with self.assertRaisesRegex(catalog_l10n.L10nError, "missing language"):
            catalog_l10n.load_registry(path)
        long_name = "x" * 41
        path = self.write_registry({"demo": {
            "en": {"name": long_name, "description": "x"},
            "ja": {"name": "デモ", "description": "y"}}})
        with self.assertRaisesRegex(catalog_l10n.L10nError, "name exceeds 40"):
            catalog_l10n.load_registry(path)

    def test_unsupported_field_and_language_fail(self):
        path = self.write_registry({"demo": {
            "en": {"name": "Demo", "description": "x", "tags": ["a"]},
            "ja": {"name": "デモ", "description": "y"}}})
        with self.assertRaisesRegex(catalog_l10n.L10nError, "unsupported field"):
            catalog_l10n.load_registry(path)
        path = self.write_registry({"demo": {
            "en": {"name": "Demo", "description": "x"},
            "ja": {"name": "デモ", "description": "y"},
            "fr": {"name": "Démo", "description": "z"}}})
        with self.assertRaisesRegex(catalog_l10n.L10nError, "unsupported language"):
            catalog_l10n.load_registry(path)

    def test_cli_check_passes_on_the_real_registry(self):
        self.assertEqual(catalog_l10n.main(["check"]), 0)


if __name__ == "__main__":
    unittest.main()
