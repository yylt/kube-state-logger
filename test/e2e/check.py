#!/usr/bin/env python3
"""Real-cluster assertions; stdlib only. kubectl logs mixes stdout/stderr."""
import datetime
import json
import os
from pathlib import Path
import subprocess
import sys
import time


def records(text):
    # Ignore klog / diagnostics, never interpret matching text as a record.
    for line in text.splitlines():
        try:
            value = json.loads(line)
        except json.JSONDecodeError:
            continue
        if isinstance(value, dict) and isinstance(value.get("kind"), str):
            yield value


def baseline(rows):
    return {r.get("flow") for r in rows if r.get("kind") == "internal.baseline_ready"} >= {"node", "event"}


def render(source, image, config):
    # kubectl create can print separate JSON documents or a List.
    items = []
    source = source.strip()
    while source:
        obj, end = json.JSONDecoder().raw_decode(source)
        items.extend(obj.get("items", [obj]))
        source = source[end:].lstrip()
    for item in items:
        if item["kind"] == "ConfigMap" and item["metadata"]["name"] == "kube-state-logger":
            item["data"]["config.yaml"] = config
        if item["kind"] == "Deployment":
            item["spec"]["replicas"] = 2
            container = item["spec"]["template"]["spec"]["containers"][0]
            container["image"] = image
            container["imagePullPolicy"] = "Never"
            container["resources"] = {"requests": {"cpu": "50m", "memory": "64Mi"}, "limits": {"memory": "512Mi"}}
    return {"apiVersion": "v1", "kind": "List", "items": items}


def self_test():
    mixed = 'I1202 stderr baseline_ready event delta 7\n{"kind":"diagnostic","message":"internal.baseline_ready"}\n'
    assert not baseline(list(records(mixed)))
    good = '\n'.join(json.dumps({"kind": "internal.baseline_ready", "flow": f}) for f in ("node", "event"))
    assert baseline(list(records(mixed + good)))
    assert list(records('{"kind":"event","count":10,"delta":7}\n'))[0]["delta"] == 7
    config = (Path(__file__).resolve().parents[2] / "configs/default.yaml").read_text()
    cm = {"kind": "ConfigMap", "metadata": {"name": "kube-state-logger"}, "data": {"config.yaml": "leaderElection:\n  enabled: false\n"}}
    deployment = {"kind": "Deployment", "spec": {"replicas": 1, "template": {"spec": {"containers": [{"name": "kube-state-logger"}]}}}}
    for source in (json.dumps(cm) + "\n" + json.dumps(deployment), json.dumps({"items": [cm, deployment]})):
        rendered = render(source, "test:e2e", config)
        actual_cm, actual_deployment = rendered["items"]
        assert actual_cm["data"]["config.yaml"] == config
        assert actual_deployment["spec"]["replicas"] == 2
        container = actual_deployment["spec"]["template"]["spec"]["containers"][0]
        assert container["image"] == "test:e2e" and container["imagePullPolicy"] == "Never"
        assert container["name"] == "kube-state-logger"
    print("e2e JSON parser and manifest renderer self-tests passed")


def main():
    artifacts = Path(os.environ["RUN_ARTIFACTS"])
    cluster = os.environ["KIND_CLUSTER_NAME"]

    def kubectl(*args, body=None):
        result = subprocess.run(
            [os.environ["KUBECTL"], "--context", "kind-" + cluster, "--request-timeout=10s", *args],
            input=json.dumps(body) if body is not None else None,
            capture_output=True, text=True, timeout=20,
        )
        if result.returncode:
            raise RuntimeError(result.stderr.strip())
        return result.stdout

    def get(*args):
        return json.loads(kubectl("get", *args, "-o", "json"))

    def wait(label, probe, seconds=120):
        deadline = time.monotonic() + seconds
        last = "condition false"
        while time.monotonic() < deadline:
            try:
                value = probe()
                if value:
                    print("PASS:", label, flush=True)
                    return value
            except (RuntimeError, subprocess.TimeoutExpired) as exc:
                last = str(exc)
            time.sleep(2)
        raise AssertionError(f"Timed out waiting for {label}: {last}")

    def pods():
        return get("pods", "-n", "kube-system", "-l", "app=kube-state-logger")["items"]

    def logs(pod):
        text = kubectl("logs", "-n", "kube-system", pod, "-c", "kube-state-logger")
        (artifacts / (pod + ".log")).write_text(text)
        return list(records(text))

    def leader(exclude=""):
        lease = get("lease", "kube-state-logger", "-n", "kube-system")
        (artifacts / "lease.json").write_text(json.dumps(lease, indent=2))
        holder = lease["spec"].get("holderIdentity", "")
        for pod in pods():
            name = pod["metadata"]["name"]
            if name != exclude and not pod["metadata"].get("deletionTimestamp") and holder.startswith(name + "_"):
                return name
        return None

    initial = wait("two ready replicas", lambda: len([
        p for p in pods() if not p["metadata"].get("deletionTimestamp") and
        any(c["type"] == "Ready" and c["status"] == "True" for c in p["status"].get("conditions", []))
    ]) == 2)
    del initial
    old = wait("Lease holder is a logger pod", leader)
    wait("leader node/event baseline_ready", lambda: baseline(logs(old)))
    standby = [p["metadata"]["name"] for p in pods() if p["metadata"]["name"] != old]
    assert len(standby) == 1
    def assert_standby():
        assert not any(r["kind"].startswith(("node.", "internal.baseline_")) or r["kind"] == "event"
                       for r in logs(standby[0])), "standby unexpectedly collecting"

    assert_standby()

    node = get("nodes")["items"][0]
    node_name, node_uid = node["metadata"]["name"], node["metadata"]["uid"]
    label_value = "run-" + str(time.time_ns())
    changed = json.loads(kubectl("label", "node", node_name, "e2e.kube-state-logger/test=" + label_value, "--overwrite", "-o", "json"))

    def node_changed(pod, value):
        # The unique label value correlates the mutation; kubectl label's printed
        # object is not guaranteed to carry the committed patch resourceVersion.
        return any(r["kind"] == "node.diff" and r.get("object", {}).get("uid") == node_uid
                   and bool(r.get("resourceVersion"))
                   and any(c.get("path") == "/metadata/labels/e2e.kube-state-logger~1test" and c.get("new") == value
                           for c in r.get("changes", [])) for r in logs(pod))

    wait("Node label JSON diff", lambda: node_changed(old, label_value))
    event_name = "ksl-e2e-" + str(time.time_ns())
    now = datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")
    event = {
        "apiVersion": "events.k8s.io/v1", "kind": "Event",
        "metadata": {"name": event_name, "namespace": "default"},
        "eventTime": now, "series": {"count": 3, "lastObservedTime": now},
        "action": "E2E", "reason": "E2EProbe", "type": "Normal", "note": "kube-state-logger e2e",
        "reportingController": "e2e.kube-state-logger", "reportingInstance": "e2e",
        "regarding": {"apiVersion": "v1", "kind": "Node", "name": node_name, "uid": node_uid},
    }
    created = json.loads(kubectl("create", "-f", "-", "-o", "json", body=event))
    event_uid = created["metadata"]["uid"]

    def event_seen(op, count, delta, pod=None):
        return any(r["kind"] == "event" and r.get("object", {}).get("uid") == event_uid
                   and r.get("object", {}).get("apiVersion") == "events.k8s.io/v1"
                   and r.get("op") == op and r.get("count") == count and "delta" in r and r["delta"] == delta
                   and (op != "add" or r.get("baselineReason") == "first_observation") for r in logs(pod or old))

    wait("Event ADDED count=3 delta=null", lambda: event_seen("add", 3, None))
    kubectl("patch", "events.events.k8s.io", event_name, "-n", "default", "--type=merge", "-p", json.dumps({"series": {"count": 10, "lastObservedTime": now}}))
    wait("Event series count 3->10 delta=7", lambda: event_seen("update", 10, 7))
    assert_standby()
    # Preserve old-leader evidence before deletion; require another replica to
    # acquire the Lease and resume both streams, without assuming which one wins.
    logs(old)
    kubectl("delete", "pod", old, "-n", "kube-system", "--grace-period=0", "--force", "--wait=false")
    new = wait("different pod becomes Lease holder", lambda: leader(old), seconds=150)
    wait("new leader rebuilds both baselines", lambda: baseline(logs(new)))
    after = label_value + "-takeover"
    changed = json.loads(kubectl("label", "node", node_name, "e2e.kube-state-logger/test=" + after, "--overwrite", "-o", "json"))
    wait("new leader emits Node diff after baseline", lambda: node_changed(new, after))
    kubectl("patch", "events.events.k8s.io", event_name, "-n", "default", "--type=merge", "-p", json.dumps({"series": {"count": 12, "lastObservedTime": now}}))
    wait("new leader preserves Event baseline count 10->12 delta=2", lambda: event_seen("update", 12, 2, new))
    summary = {"result": "passed", "oldLeader": old, "newLeader": new, "nodeUID": node_uid, "eventUID": event_uid,
               "checks": ["two replicas", "baseline node/event", "node label diff", "event add", "series delta 7", "Lease leader takeover", "new leader baseline", "post-takeover diff", "post-takeover event delta 2", "standby silent before takeover"]}
    (artifacts / "result.json").write_text(json.dumps(summary, indent=2) + "\n")
    print("PASS: all real-cluster e2e assertions", flush=True)


if __name__ == "__main__":
    if sys.argv[1:] == ["--self-test"]:
        self_test()
    elif sys.argv[1:2] == ["--render"]:
        json.dump(render(Path(sys.argv[2]).read_text(), sys.argv[3], Path(sys.argv[4]).read_text()), sys.stdout)
    else:
        main()
