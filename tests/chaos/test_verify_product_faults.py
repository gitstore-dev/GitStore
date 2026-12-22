# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors
import copy
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import time
import unittest

from verify_product_faults import CASES, validate

KEYSPACE = {"keyspace": "gitstore_t027_owned", "namespaceUID": "owned-namespace-uid",
            "containerID": "owned-scylla-container", "containerReceiptSHA256": "a" * 64}
RECEIPT = {"domain": "product", "kind": "physical", "exitCode": 0, "injected": True, "restored": True,
           "faultObserved": True, "faultWindow": {"confirmed": True}, "domainRecoveryVerified": False,
           "productKeyspace": dict(KEYSPACE), "processEpochs": {"before": "a", "after": "b"}}
FACTS = {
    "process-interruption": {"peerUnchanged": True, "duplicateEffects": 0},
    "lost-acknowledgement": {"acknowledgementLost": True, "sameIntentRetried": True, "duplicateEffects": 0},
    "stale-delayed-writer": {"staleWriterFenced": True, "acceptedStaleWrites": 0, "rejectedStaleWrites": 3},
    "cdc-replay": {"cursorResumed": True, "duplicateEffects": 0, "lostEvents": 0, "replayedEvents": 7},
    "namespace-recreation": {"oldIncarnationRejected": True, "newIncarnationAccepted": True,
                             "acceptedOldIncarnationWrites": 0},
    "domain-restoration": {"fencesRestored": True, "retiredShardRejected": True, "acceptedRetiredShardWrites": 0},
}


def make(case):
    doc = {"schemaVersion": 1, "domain": "product", "runId": "run-1", "case": case,
           "source": "owned-phase-fault", "deployedProof": False,
           "ownership": {"owner": "owned-test", "verified": True, **KEYSPACE},
           "intents": {"expected": 1000, "ids": ["i%d" % n for n in range(1000)], "pageSize": 200, "pages": 5,
                       "recovered": 1000, "remaining": 0},
           "recovery": {"millis": 120000, "retries": 2, "replicas": 2}, "facts": dict(FACTS[case])}
    return doc


class ProductFaultContract(unittest.TestCase):
    def test_every_named_case_is_accepted(self):
        for case in CASES:
            self.assertEqual(validate(make(case)), [], case)

    def test_unsupported_case_rejected(self):
        doc = make("lost-acknowledgement")
        doc["case"] = "network-partition"
        self.assertIn("unsupported", validate(doc)[0])

    def test_declared_fault_cannot_claim_deployed_proof(self):
        doc = make("namespace-recreation")
        doc["deployedProof"] = True
        self.assertTrue(validate(doc))

    def test_forged_inline_receipt_and_physical_claim_rejected(self):
        doc = make("process-interruption")
        doc["source"] = "physical-receipt"
        doc["physicalReceipt"] = dict(copy.deepcopy(RECEIPT), profile="api-restart")
        self.assertTrue(validate(doc))
        doc["deployedProof"] = True
        self.assertTrue(validate(doc))

    def test_physical_source_requires_runner_evidence(self):
        doc = make("process-interruption")
        doc["source"] = "physical-receipt"
        self.assertTrue(validate(doc))

    def test_full_thousand_id_set_required(self):
        doc = make("cdc-replay")
        doc["intents"]["ids"] = doc["intents"]["ids"][:999] + ["i0"]
        self.assertTrue(validate(doc))
        doc = make("cdc-replay")
        doc["intents"]["ids"][0] = ""
        self.assertTrue(validate(doc))
        doc = make("cdc-replay")
        doc["intents"]["remaining"] = 1
        self.assertTrue(validate(doc))

    def test_bounds_enforced(self):
        for key, value in (("millis", 300001), ("retries", 6), ("replicas", 1)):
            doc = make("stale-delayed-writer")
            doc["recovery"][key] = value
            self.assertTrue(validate(doc), key)
        doc = make("stale-delayed-writer")
        doc["intents"]["pageSize"] = 1001
        self.assertTrue(validate(doc))

    def test_unsafe_facts_rejected(self):
        for case, key, value in (("lost-acknowledgement", "duplicateEffects", 1),
                                 ("stale-delayed-writer", "acceptedStaleWrites", 1),
                                 ("cdc-replay", "replayedEvents", 0),
                                 ("domain-restoration", "retiredShardRejected", False)):
            doc = make(case)
            doc["facts"][key] = value
            self.assertTrue(validate(doc), key)

    def test_unverified_ownership_rejected(self):
        doc = make("lost-acknowledgement")
        doc["ownership"]["verified"] = False
        self.assertTrue(validate(doc))

    def test_keyspace_and_container_ownership_are_required(self):
        doc = make("lost-acknowledgement")
        del doc["ownership"]["keyspace"]
        self.assertTrue(validate(doc))
        doc = make("process-interruption")
        doc["ownership"]["containerID"] = ""
        self.assertTrue(validate(doc))

    def test_mock_runner_receipt_and_tampering(self):
        root = Path(__file__).resolve().parents[2]
        scratch = root / ".gitstore"
        scratch.mkdir(exist_ok=True)
        with tempfile.TemporaryDirectory(prefix="chaos-action-test-", dir=scratch) as work:
            work = Path(work)
            docker = work / "docker"
            docker.write_text('''#!/usr/bin/env python3
import json, os, pathlib, sys
args = sys.argv[1:]
marker = pathlib.Path(os.environ["MOCK_MARKER"])
if args[0] == "run":
    marker.write_text("done")
    sys.exit(0)
if args[0] != "inspect":
    sys.exit(23)
selector = args[1]
ids = {"gitstore-unit-api-a": "api-a", "gitstore-unit-api-b": "api-b", "scylla-id": "scylla-id", "api-a": "api-a"}
identity = ids[selector]
epoch = "after" if identity == "api-a" and marker.exists() else "before"
print(json.dumps([{"Id": identity, "Name": "/" + selector, "Config": {"Labels": {"com.docker.compose.project": "owned-test"}}, "State": {"StartedAt": epoch, "Running": True, "Paused": False}}]))
''')
            docker.chmod(0o700)
            keyspace = {"schema": "t027.owned-keyspace/v1", "keyspace": "gitstore_t027_owned", "owner": "owned-test",
                        "ownershipLabel": "com.docker.compose.project", "namespaceUID": "12345678-1234-1234-1234-123456789abc",
                        "containerReceipt": {"containerID": "scylla-id", "owner": "owned-test", "ownershipLabel": "com.docker.compose.project", "role": "scylla"}}
            keypath = work / "keyspace.json"
            keypath.write_text(json.dumps(keyspace))
            now = time.time_ns() // 1000000
            env = dict(os.environ, PATH=str(work) + os.pathsep + os.environ["PATH"], MOCK_MARKER=str(work / "marker"),
                       CHAOS_PRODUCT="1", CHAOS_CONFIRM="1", CHAOS_OWNER="owned-test", CHAOS_TARGET="gitstore-unit-api-a",
                       CHAOS_PEER_TARGET="gitstore-unit-api-b", CHAOS_PRODUCT_KEYSPACE=keyspace["keyspace"],
                       CHAOS_PRODUCT_NAMESPACE_UID=keyspace["namespaceUID"], CHAOS_PRODUCT_KEYSPACE_RECEIPT=str(keypath),
                       CHAOS_WINDOW_START_MILLIS=str(now - 1000), CHAOS_WINDOW_END_MILLIS=str(now + 28000),
                       CHAOS_RUN_ID="run-1", CHAOS_EVIDENCE_DIR=str(work / "evidence"))
            subprocess.run(["bash", str(root / "scripts/run-chaos.sh"), "api-restart"], env=env, check=True, capture_output=True)
            evidence = work / "evidence/api-restart/run-1"
            doc = make("process-interruption")
            doc["source"] = "physical-receipt"
            doc["ownership"]["namespaceUID"] = keyspace["namespaceUID"]
            doc["ownership"]["containerID"] = "scylla-id"
            doc["ownership"]["containerReceiptSHA256"] = hashlib.sha256(json.dumps(keyspace["containerReceipt"], separators=(",", ":")).encode()).hexdigest()
            self.assertEqual(validate(doc, evidence), [])
            attestation = work / "attestation.json"
            attestation.write_text(json.dumps(doc))
            result = subprocess.run(["python3", str(root / "tests/chaos/verify_product_faults.py"), str(attestation), str(evidence)], check=True, capture_output=True, text=True)
            self.assertEqual(json.loads(result.stdout), {"mode": "consistency-only", "deployedProof": False, "valid": True})
            action_path = evidence / "physical-action-receipt.json"
            original = action_path.read_text()
            action = json.loads(original)
            action["owner"] = "other"
            action_path.write_text(json.dumps(action))
            self.assertTrue(validate(doc, evidence), "receipt hash mismatch")
            action_path.write_text(original)
            target = evidence / "target-after.json"
            old = target.read_bytes()
            target.write_bytes(old + b" ")
            self.assertTrue(validate(doc, evidence), "evidence hash mismatch")
            target.unlink()
            self.assertTrue(validate(doc, evidence), "missing evidence")
            target.write_bytes(old)
            def replace_capture(name, mutate):
                path = evidence / name
                old_bytes = path.read_bytes()
                capture = json.loads(old_bytes)
                mutate(capture[0])
                path.write_text(json.dumps(capture))
                action = json.loads(original)
                action["evidence"][name] = hashlib.sha256(path.read_bytes()).hexdigest()
                content = {key: value for key, value in action.items() if key != "sha256"}
                action["sha256"] = hashlib.sha256(json.dumps(content, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
                action_path.write_text(json.dumps(action))
                self.assertTrue(validate(doc, evidence), name)
                path.write_bytes(old_bytes)
                action_path.write_text(original)
            replace_capture("target-after.json", lambda value: value["State"].update(StartedAt="forged-epoch"))
            replace_capture("target-after.json", lambda value: value["ownership"].update(owner="foreign-owner"))
            doc["ownership"]["namespaceUID"] = "stale_namespace"
            self.assertTrue(validate(doc, evidence), "stale namespace")
            doc["ownership"]["namespaceUID"] = keyspace["namespaceUID"]
            doc["ownership"]["owner"] = "other"
            self.assertTrue(validate(doc, evidence), "wrong owner")
            doc["ownership"]["owner"] = "owned-test"
            doc["deployedProof"] = True
            self.assertTrue(validate(doc, evidence))


if __name__ == "__main__":
    unittest.main()
