#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors
"""Validate Product listing recovery fault attestations (spec 079 T027).

Offline only: it reads one JSON attestation, never contacts a deployment and
never upgrades a declared phase fault into physical or deployed proof.
"""
import hashlib
import json
from pathlib import Path
import re
import sys

PENDING_INTENTS = 1000
MAX_RECOVERY_MILLIS = 300_000
MAX_RETRIES = 5
MAX_PAGES = 10
MAX_PAGE_SIZE = 1000
REPLICAS = 2
SHA256_RE = re.compile(r"^[a-f0-9]{64}$")
KEYSPACE_RE = re.compile(r"^[a-z][a-z0-9_]{0,47}$")

CASES = {
    "process-interruption": {"physical": True, "profiles": ("api-restart", "controller-restart"),
                             "require_true": ("peerUnchanged",), "require_zero": ("duplicateEffects",)},
    "lost-acknowledgement": {"require_true": ("acknowledgementLost", "sameIntentRetried"),
                             "require_zero": ("duplicateEffects",)},
    "stale-delayed-writer": {"require_true": ("staleWriterFenced",), "require_zero": ("acceptedStaleWrites",),
                             "require_positive": ("rejectedStaleWrites",)},
    "cdc-replay": {"physical": True, "profiles": ("journal-interruption",),
                   "require_true": ("cursorResumed",), "require_zero": ("duplicateEffects", "lostEvents"),
                   "require_positive": ("replayedEvents",)},
    "namespace-recreation": {"require_true": ("oldIncarnationRejected", "newIncarnationAccepted"),
                             "require_zero": ("acceptedOldIncarnationWrites",)},
    "domain-restoration": {"require_true": ("fencesRestored", "retiredShardRejected"),
                           "require_zero": ("acceptedRetiredShardWrites",)},
}
SOURCES = ("owned-phase-fault", "physical-receipt")


def is_int(value):
    return isinstance(value, int) and not isinstance(value, bool)


def load_evidence(directory, doc):
    """Check bundle consistency, not authenticity; hashes have no secret key."""
    root = Path(directory)
    def read(name):
        path = root / name
        if path.is_symlink() or not path.is_file() or path.stat().st_size > 1024 * 1024:
            raise ValueError("missing or unsafe evidence file: " + name)
        return path.read_bytes()
    action = json.loads(read("physical-action-receipt.json"))
    if not isinstance(action, dict):
        raise ValueError("invalid action receipt")
    digest = action.get("sha256")
    content = {key: value for key, value in action.items() if key != "sha256"}
    canonical = json.dumps(content, sort_keys=True, separators=(",", ":")).encode()
    if digest != hashlib.sha256(canonical).hexdigest():
        raise ValueError("action receipt hash mismatch")
    profile = action.get("profile")
    names = {"metadata.json", "target-before.json", "target-after.json", "pumba.log",
             "keyspace-receipt.json", "scylla-before.json"}
    names |= {"peer-before.json", "peer-after.json"} if profile == "api-restart" else {"target-during.json"}
    hashes = action.get("evidence")
    if not isinstance(hashes, dict) or set(hashes) != names:
        raise ValueError("incomplete evidence manifest")
    data = {name: read(name) for name in names}
    if any(hashes[name] != hashlib.sha256(data[name]).hexdigest() for name in names):
        raise ValueError("evidence hash mismatch")
    metadata = json.loads(data["metadata.json"])
    keyspace = json.loads(data["keyspace-receipt.json"])
    def state(name):
        value = json.loads(data[name])
        if not isinstance(value, list) or len(value) != 1 or not isinstance(value[0], dict):
            raise ValueError("invalid container capture")
        return value[0]
    before, after, scylla = (state(name) for name in ("target-before.json", "target-after.json", "scylla-before.json"))
    owner = doc.get("ownership") or {}
    label = action.get("ownershipLabel")
    identity = {"label": label, "owner": owner.get("owner")}
    container = keyspace.get("containerReceipt") or {}
    compact = json.dumps(container, separators=(",", ":")).encode()
    product = metadata.get("productKeyspace") or {}
    window = metadata.get("faultWindow") or {}
    epochs = metadata.get("processEpochs") or {}
    if not (action.get("schema") == "product-action-receipt/v1" and action.get("runId") == doc.get("runId") == metadata.get("runId")
            and action.get("owner") == owner.get("owner") and label and metadata.get("ownership") == identity
            and action.get("keyspace") == owner.get("keyspace") == keyspace.get("keyspace") == product.get("keyspace")
            and action.get("namespaceUID") == owner.get("namespaceUID") == keyspace.get("namespaceUID", action.get("namespaceUID")) == product.get("namespaceUID")
            and action.get("namespaceUID") and keyspace.get("schema") == "t027.owned-keyspace/v1"
            and keyspace.get("owner") == identity["owner"] and keyspace.get("ownershipLabel") == label
            and container.get("owner") == identity["owner"] and container.get("ownershipLabel") == label and container.get("role") == "scylla"
            and container.get("containerID") == scylla.get("Id") == owner.get("containerID") == product.get("containerID")
            and hashlib.sha256(compact).hexdigest() == owner.get("containerReceiptSHA256") == product.get("containerReceiptSHA256")
            and hashlib.sha256(data["keyspace-receipt.json"]).hexdigest() == product.get("keyspaceReceiptSHA256")
            and scylla.get("ownership") == identity and before.get("ownership") == identity == after.get("ownership")
            and before.get("Id") == action.get("targetIDBefore") == action.get("targetIDAfter") == after.get("Id") == metadata.get("targetId")
            and profile == metadata.get("profile") and epochs.get("before") == before.get("State", {}).get("StartedAt")
            and epochs.get("after") == after.get("State", {}).get("StartedAt")
            and action.get("injectionStartedMillis") == window.get("injectionStartedMillis")
            and action.get("completedMillis") == window.get("completedMillis")
            and all(is_int(window.get(k)) for k in ("startMillis", "endMillis", "injectionStartedMillis", "completedMillis"))
            and 0 < window["endMillis"] - window["startMillis"] <= 30000
            and window["startMillis"] <= window["injectionStartedMillis"] < window["completedMillis"] <= window["endMillis"]):
        raise ValueError("ownership, identity or window evidence mismatch")
    if profile == "api-restart":
        peer_before, peer_after = state("peer-before.json"), state("peer-after.json")
        if not (peer_before.get("ownership") == identity == peer_after.get("ownership") and
                peer_before.get("Id") == peer_after.get("Id") != before.get("Id") and
                peer_before.get("State", {}).get("StartedAt") == peer_after.get("State", {}).get("StartedAt")):
            raise ValueError("peer evidence mismatch")
    else:
        during = state("target-during.json")
        if not (during.get("Id") == before.get("Id") and during.get("ownership") == identity and during.get("State", {}).get("Paused") is True):
            raise ValueError("pause evidence mismatch")
    return metadata


def validate(doc, evidence_dir=None):
    """Return a list of violations; an empty list means the contract holds."""
    errors = []

    def need(condition, message):
        if not condition:
            errors.append(message)

    need(isinstance(doc, dict) and doc.get("schemaVersion") == 1, "schemaVersion must be 1")
    if not isinstance(doc, dict):
        return errors
    need(doc.get("domain") == "product", "domain must be product")
    need(isinstance(doc.get("runId"), str) and re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,127}", doc["runId"]),
         "runId is invalid")
    case = doc.get("case")
    spec = CASES.get(case)
    if spec is None:
        return errors + ["unsupported fault case: %r" % (case,)]
    need(doc.get("source") in SOURCES, "unsupported attestation source")
    need(doc.get("deployedProof") is False, "deployedProof must be false")

    owner = doc.get("ownership")
    need(isinstance(owner, dict) and owner.get("owner") and owner.get("verified") is True,
         "verified test ownership is required")
    if isinstance(owner, dict):
        need(isinstance(owner.get("keyspace"), str) and KEYSPACE_RE.fullmatch(owner["keyspace"] or ""),
             "an explicitly owned keyspace is required")
        need(isinstance(owner.get("containerID"), str) and owner.get("containerID"),
             "an owned container receipt is required")
        need(isinstance(owner.get("containerReceiptSHA256"), str) and
             SHA256_RE.fullmatch(owner["containerReceiptSHA256"] or ""),
             "the owned container receipt digest is required")

    need("physicalReceipt" not in doc, "inline physical receipts are untrusted")
    receipt = None
    if doc.get("source") == "physical-receipt":
        if evidence_dir is None:
            errors.append("runner evidence directory is required")
        else:
            try:
                receipt = load_evidence(evidence_dir, doc)
            except (OSError, ValueError, TypeError, KeyError, AttributeError) as error:
                errors.append("invalid runner evidence: %s" % error)
    if spec.get("physical") and doc.get("source") == "physical-receipt":
        need(isinstance(receipt, dict), "physical receipt is required")
    if isinstance(receipt, dict):
        need(receipt.get("domain") == "product" and receipt.get("kind") == "physical", "receipt is not a Product physical receipt")
        need(receipt.get("profile") in spec.get("profiles", ()), "receipt profile does not match the case")
        need(receipt.get("exitCode") == 0 and receipt.get("injected") is True and receipt.get("restored") is True
             and receipt.get("faultObserved") is True and (receipt.get("faultWindow") or {}).get("confirmed") is True,
             "receipt does not confirm an injected, observed and restored fault")
        need(receipt.get("domainRecoveryVerified") is False,
             "a physical receipt cannot itself verify domain recovery")
        product_keyspace = receipt.get("productKeyspace")
        need(isinstance(product_keyspace, dict) and isinstance(owner, dict) and
             product_keyspace.get("keyspace") == owner.get("keyspace") and
             product_keyspace.get("containerID") == owner.get("containerID") and
             product_keyspace.get("containerReceiptSHA256") == owner.get("containerReceiptSHA256") and
             product_keyspace.get("namespaceUID"),
             "physical receipt must bind the same owned keyspace and container receipt")
        epochs = receipt.get("processEpochs") or {}
        if receipt.get("profile") != "journal-interruption":
            need(epochs.get("before") and epochs.get("before") != epochs.get("after"), "process epoch did not change")
    elif spec.get("physical"):
        need(doc.get("source") == "owned-phase-fault" and doc.get("deployedProof") is not True,
             "case needs a physical receipt or an explicitly non-deployed phase declaration")

    intents = doc.get("intents")
    if isinstance(intents, dict):
        ids = intents.get("ids")
        need(intents.get("expected") == PENDING_INTENTS and isinstance(ids, list) and len(ids) == PENDING_INTENTS
             and all(isinstance(uid, str) and uid.strip() for uid in ids) and len(set(ids)) == PENDING_INTENTS, "the full 1,000 unique pending intent IDs are required")
        need(is_int(intents.get("pageSize")) and 0 < intents["pageSize"] <= MAX_PAGE_SIZE
             and is_int(intents.get("pages")) and 0 < intents["pages"] <= MAX_PAGES, "listing pages are unbounded")
        need(intents.get("recovered") == PENDING_INTENTS and intents.get("remaining") == 0,
             "all pending intents must recover with none remaining")
    else:
        errors.append("intents section is required")

    recovery = doc.get("recovery")
    if isinstance(recovery, dict):
        need(is_int(recovery.get("millis")) and 0 <= recovery["millis"] <= MAX_RECOVERY_MILLIS,
             "recovery exceeded the five-minute objective")
        need(is_int(recovery.get("retries")) and 0 <= recovery["retries"] <= MAX_RETRIES, "retries are unbounded")
        need(recovery.get("replicas") == REPLICAS, "two live API replicas are required")
    else:
        errors.append("recovery section is required")

    facts = doc.get("facts")
    if isinstance(facts, dict):
        for key in spec.get("require_true", ()):
            need(facts.get(key) is True, "%s must be true" % key)
        for key in spec.get("require_zero", ()):
            need(is_int(facts.get(key)) and facts[key] == 0, "%s must be 0" % key)
        for key in spec.get("require_positive", ()):
            need(is_int(facts.get(key)) and facts[key] > 0, "%s must be positive" % key)
    else:
        errors.append("facts section is required")
    return errors


def main(argv):
    if len(argv) not in (2, 3):
        print("usage: verify_product_faults.py <attestation.json> [runner-evidence-directory]", file=sys.stderr)
        return 2
    try:
        with open(argv[1], encoding="utf-8") as handle:
            errors = validate(json.load(handle), argv[2] if len(argv) == 3 else None)
    except (OSError, ValueError) as error:
        errors = ["unreadable attestation: %s" % error]
    for error in errors:
        print("rejected: " + error, file=sys.stderr)
    print(json.dumps({"mode": "consistency-only", "deployedProof": False, "valid": not errors}))
    return 1 if errors else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
