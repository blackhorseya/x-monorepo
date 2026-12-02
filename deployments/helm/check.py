#!/usr/bin/env python3
"""Assertions on rendered manifests that lint / schema validation cannot make.

Run by `task helm-check` after helm lint and kubeconform, per ci/ profile:

    helm template t deployments/helm/x-monorepo -f <profile> | deployments/helm/check.py <profile>

The chart derives Kubernetes numbers from the apps' own shutdown behaviour; this is
the only logic in it, so it is the only thing tested here.
"""

import os
import re
import subprocess
import sys

import yaml

CHART = os.path.join(os.path.dirname(os.path.abspath(__file__)), "x-monorepo")


def main(profile: str) -> None:
    values = load_values(profile)
    docs = {}
    for d in yaml.safe_load_all(sys.stdin):
        if d:
            docs[(d["kind"], d["metadata"]["name"])] = d

    # The config file the pods read, parsed as the app parses it: YAML 1.1 turns an unquoted
    # off / on / yes / no into a boolean, and config.Load rejects `auth.mode: false`.
    cfg = yaml.safe_load(one(docs, "ConfigMap", "")["data"]["config.yaml"])
    check(cfg["auth"]["mode"] in ("off", "optional", "required"), f'auth.mode rendered as {cfg["auth"]["mode"]!r}')
    for path, v in walk(cfg):
        check(not isinstance(v, bool) or path[-1] in ("docs", "insecure", "enabled"), f"{'.'.join(path)} rendered as boolean {v!r}")

    # auth.oidc: the list reaches the app as written (a mangled issuer or an off-by-default
    # `enabled` would turn the verifier on or off silently); lists are not walked above.
    oidc = cfg["auth"]["oidc"]
    expect(oidc["enabled"], values["config"]["auth"]["oidc"]["enabled"], "auth.oidc.enabled")
    expect(oidc["issuers"], values["config"]["auth"]["oidc"]["issuers"], "auth.oidc.issuers")
    for n, issuer in enumerate(oidc["issuers"]):
        check(issuer.get("issuer") and issuer.get("audience"), f"auth.oidc.issuers[{n}] needs issuer and audience")
        check(isinstance(issuer.get("allow_insecure_issuer", False), bool), f"auth.oidc.issuers[{n}].allow_insecure_issuer rendered as {issuer.get('allow_insecure_issuer')!r}")

    rpc = one(docs, "Deployment", "-rpc")
    worker = one(docs, "Deployment", "-worker")
    spec = rpc["spec"]["template"]["spec"]
    c = spec["containers"][0]
    env = {e["name"]: e.get("value") for e in c["env"]}
    sd = values["rpc"]["shutdown"]

    # rpc: the pod outlives delay + drain; readiness notices the 503 within delay.
    expect(spec["terminationGracePeriodSeconds"],
           sd["delaySeconds"] + sd["timeoutSeconds"] + sd["graceMarginSeconds"],
           "rpc terminationGracePeriodSeconds = delay + timeout + margin")
    expect(env["APP_HTTP_SHUTDOWN_DELAY"], f'{sd["delaySeconds"]}s', "APP_HTTP_SHUTDOWN_DELAY")
    expect(env["APP_HTTP_SHUTDOWN_TIMEOUT"], f'{sd["timeoutSeconds"]}s', "APP_HTTP_SHUTDOWN_TIMEOUT")
    check(c["readinessProbe"]["periodSeconds"] <= sd["delaySeconds"], "readiness period <= shutdown delay")
    expect(c["readinessProbe"]["httpGet"]["path"], "/api/readyz", "readiness path")
    expect(c["livenessProbe"]["httpGet"]["path"], "/api/healthz", "liveness path")
    expect(c["ports"][0]["containerPort"], int(values["config"]["http"]["addr"].rsplit(":", 1)[1]), "containerPort = http.addr")
    check(("replicas" in rpc["spec"]) != values["rpc"]["autoscaling"]["enabled"], "replicas omitted iff autoscaling")

    # worker: no HTTP server, so no probes; grace > 8s drain + 10s router close.
    wc = worker["spec"]["template"]["spec"]["containers"][0]
    check("livenessProbe" not in wc and "readinessProbe" not in wc, "worker has no probes")
    check(worker["spec"]["template"]["spec"]["terminationGracePeriodSeconds"] > 18, "worker grace > 18s")

    wa = values["worker"]["autoscaling"]
    check(("replicas" in worker["spec"]) != wa["enabled"], "worker replicas omitted iff autoscaling")
    hpa, so = find(docs, "HorizontalPodAutoscaler", "-worker"), find(docs, "ScaledObject", "-worker")
    check((hpa is not None) == (wa["enabled"] and wa["metric"] == "cpu"), "worker HPA iff autoscaling cpu")
    check((so is not None) == (wa["enabled"] and wa["metric"] == "lag"), "worker ScaledObject iff autoscaling lag")
    behavior = wa.get("behavior") or None
    if hpa:
        expect(hpa["spec"].get("behavior"), behavior, "worker HPA behavior passthrough")
    if so:
        expect(so["spec"].get("advanced", {}).get("horizontalPodAutoscalerConfig", {}).get("behavior"), behavior, "ScaledObject HPA behavior passthrough")
        trig = so["spec"]["triggers"][0]
        group = values["config"]["worker"]["consumer_group"]
        check(trig["type"] == "prometheus" and "max(" in trig["metadata"]["query"] and f'consumer_group=~"{group}\\\\..*"' in trig["metadata"]["query"],
              f'lag query takes max over the {group}.* groups: {trig["metadata"]["query"]}')
        expect(trig["metadata"]["threshold"], str(wa["lag"]["threshold"]), "lag threshold")
        expect(so["spec"]["scaleTargetRef"]["name"], worker["metadata"]["name"], "ScaledObject targets the worker")

    # config overlay (APP_CONFIG_OVERLAY): set iff configOverlay.volume is. Every workload mounts the same volume
    # and points APP_CONFIG_OVERLAY at it, the migrate hook included; unset means no volume, no env, no hook.
    overlay = bool(values["configOverlay"]["volume"])
    job = find(docs, "Job", "-migrate")
    check((job is not None) == (overlay and values["migrate"]["enabled"]), "migrate Job iff migrate.enabled and an overlay is set")
    if job:
        expect(job["metadata"]["annotations"]["helm.sh/hook"], "pre-install,pre-upgrade", "migrate hook")
    cron = find(docs, "CronJob", "-prune")
    pods = [("rpc", rpc["spec"]["template"]["spec"]), ("worker", worker["spec"]["template"]["spec"])]
    if cron:
        pods.append(("prune", cron["spec"]["jobTemplate"]["spec"]["template"]["spec"]))
    if job:
        pods.append(("migrate", job["spec"]["template"]["spec"]))
    sa = values["serviceAccount"]
    want_file = f'/etc/x-monorepo-overlay/{values["configOverlay"]["fileName"]}'
    for name, ps in pods:
        pc = ps["containers"][0]
        mounts = [m for m in pc.get("volumeMounts", []) if m["name"] == "config-overlay"]
        vols = [v for v in ps.get("volumes", []) if v["name"] == "config-overlay"]
        envs = [e for e in pc.get("env", []) if e["name"] == "APP_CONFIG_OVERLAY"]
        check("envFrom" not in pc, f"{name}: no envFrom (secrets never reach the pod as env)")
        if overlay:
            check(len(mounts) == 1 and len(vols) == 1 and len(envs) == 1, f"{name}: overlay volume, mount and APP_CONFIG_OVERLAY")
            expect(envs[0]["value"], want_file, f"{name}: APP_CONFIG_OVERLAY")
            expect(mounts[0]["mountPath"] + "/" + values["configOverlay"]["fileName"], want_file, f"{name}: overlay mounted where APP_CONFIG_OVERLAY points")
            check(mounts[0].get("readOnly") is True, f"{name}: overlay mounted read-only")
            expect({k: v for k, v in vols[0].items() if k != "name"}, values["configOverlay"]["volume"], f"{name}: overlay volume is the configured volume source")
            expect(ps.get("serviceAccountName"), sa["name"], f"{name}: runs as the pre-created ServiceAccount")
        else:
            check(not mounts and not vols and not envs, f"{name}: no overlay volume, mount or env when none is set")
    # `secrets` was removed in 0.4.0: an old values file must fail loudly, not start pods without a Postgres URL.
    r = subprocess.run(["helm", "template", "t", CHART, "-f", profile, "--set", "secrets.postgresUrl=postgres://x"], capture_output=True, text=True)
    check(r.returncode != 0 and "removed in chart 0.4.0" in " ".join(r.stderr.split()), f"a values file with `secrets` must fail to render (rc={r.returncode})")
    if overlay:
        check(find(docs, "ServiceAccount", "") is None, "no ServiceAccount rendered with an overlay (the pre-created one is used)")
        # Setting an overlay without a pre-created ServiceAccount must fail at render time, with the reason.
        for what, flags in (("serviceAccount.create=true", ["--set", "serviceAccount.create=true"]),
                            ("serviceAccount.name empty", ["--set", "serviceAccount.name="])):
            r = subprocess.run(["helm", "template", "t", CHART, "-f", profile, *flags], capture_output=True, text=True)
            check(r.returncode != 0 and "migrate pre-install hook" in " ".join(r.stderr.split()),
                  f"overlay with {what} must fail to render, naming the migrate hook (rc={r.returncode})")

    # prune: the CronJob runs the worker image with the retention from values.
    check((cron is not None) == values["prune"]["enabled"], "prune CronJob iff enabled")
    if cron:
        pc = cron["spec"]["jobTemplate"]["spec"]["template"]["spec"]["containers"][0]
        check("/worker:" in pc["image"], "prune runs the worker image")
        check(f'--older-than={values["prune"]["olderThan"]}' in pc["args"], "prune --older-than")
        for g in values["prune"]["forgetGroups"]:
            check(f"--forget-group={g}" in pc["args"], f"prune --forget-group={g}")
        expect(cron["spec"]["concurrencyPolicy"], "Forbid", "prune never overlaps itself")

    # ServiceMonitor: scrapes the rpc Service's http port at /api/metrics.
    sm = find(docs, "ServiceMonitor", "-rpc")
    check((sm is not None) == values["rpc"]["serviceMonitor"]["enabled"], "ServiceMonitor iff enabled")
    if sm:
        svc = one(docs, "Service", "-rpc")
        ep = sm["spec"]["endpoints"][0]
        expect(ep["path"], "/api/metrics", "ServiceMonitor path")
        expect(ep["port"], svc["spec"]["ports"][0]["name"], "ServiceMonitor port = the rpc Service's port name")
        check(all(svc["metadata"]["labels"].get(k) == v for k, v in sm["spec"]["selector"]["matchLabels"].items()), "ServiceMonitor selects the rpc Service")
        for k, v in values["rpc"]["serviceMonitor"]["labels"].items():
            expect(sm["metadata"]["labels"].get(k), v, f"ServiceMonitor label {k}")

    # NetworkPolicy: ingress-only, one per Deployment.
    npv = values["networkPolicy"]
    for comp in ("rpc", "worker"):
        pol = find(docs, "NetworkPolicy", f"-{comp}")
        check((pol is not None) == npv["enabled"], f"NetworkPolicy {comp} iff enabled")
        if pol:
            expect(pol["spec"]["policyTypes"], ["Ingress"], f"NetworkPolicy {comp} is ingress-only")
            expect(pol["spec"]["podSelector"]["matchLabels"].get("app.kubernetes.io/component"), comp, f"NetworkPolicy {comp} selects its pods")
    if npv["enabled"]:
        rp = one(docs, "NetworkPolicy", "-rpc")["spec"]["ingress"][0]
        expect(rp["ports"], [{"protocol": "TCP", "port": c["ports"][0]["containerPort"]}], "rpc NetworkPolicy port = http.addr")
        peers = rp.get("from", [])
        check(len(peers) == len(npv["rpc"]["ingressFrom"]), "rpc NetworkPolicy peers = ingressFrom")
        check(("from" in rp) == bool(peers), "rpc NetworkPolicy: no peers listed means any source")
        expect(one(docs, "NetworkPolicy", "-worker")["spec"]["ingress"], [], "worker NetworkPolicy denies all ingress")

    names = [e["name"] for e in c["env"]]
    check(len(names) == len(set(names)), f"rpc env has no duplicate names: {names}")

    # Every long-running app pod reads the same config file.
    for d in (rpc, worker):
        cc = d["spec"]["template"]["spec"]["containers"][0]
        check(any(e["name"] == "APP_CONFIG" for e in cc["env"]), f'{d["metadata"]["name"]}: APP_CONFIG')

    print(f"helm check {profile}: ok")


def load_values(profile: str) -> dict:
    """values.yaml with the profile merged on top (one level deep is enough here)."""
    import os
    chart = os.path.join(os.path.dirname(os.path.abspath(__file__)), "x-monorepo")
    with open(os.path.join(chart, "values.yaml")) as f:
        base = yaml.safe_load(f)
    with open(profile) as f:
        over = yaml.safe_load(f) or {}
    return merge(base, over)


def merge(a, b):
    if isinstance(a, dict) and isinstance(b, dict):
        out = dict(a)
        for k, v in b.items():
            out[k] = merge(a.get(k), v) if k in a else v
        return out
    return b


def walk(node, path=()):
    if isinstance(node, dict):
        for k, v in node.items():
            yield from walk(v, path + (str(k),))
    else:
        yield path, node


def one(docs, kind, suffix):
    d = find(docs, kind, suffix)
    if d is None:
        fail(f"no {kind} named *{suffix}")
    return d


def find(docs, kind, suffix):
    for (k, name), d in docs.items():
        if k != kind or not name.endswith(suffix):
            continue
        return d
    return None


def expect(got, want, what):
    check(got == want, f"{what}: got {got!r}, want {want!r}")


def check(ok, what):
    if not ok:
        fail(what)


def fail(msg):
    print(f"helm check FAILED: {msg}", file=sys.stderr)
    sys.exit(1)


if __name__ == "__main__":
    main(sys.argv[1])
