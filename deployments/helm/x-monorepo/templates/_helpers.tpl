{{/* Names */}}
{{- define "x-monorepo.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "x-monorepo.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "x-monorepo.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "x-monorepo.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/* Labels. component: rpc | worker | migrate | prune */}}
{{- define "x-monorepo.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ include "x-monorepo.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ include "x-monorepo.imageTag" . | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "x-monorepo.selectorLabels" -}}
app.kubernetes.io/name: {{ include "x-monorepo.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* Images */}}
{{- define "x-monorepo.imageTag" -}}
{{- default .Chart.AppVersion .Values.image.tag -}}
{{- end -}}

{{- define "x-monorepo.image" -}}
{{- printf "%s/%s:%s" .root.Values.image.registry .app (include "x-monorepo.imageTag" .root) -}}
{{- end -}}

{{/* The config overlay (APP_CONFIG_OVERLAY, #626): a second YAML that holds the secret keys only. Set when
     configOverlay.volume is non-empty; the file lives on a volume the deployer supplies (Secrets Store CSI, a
     Secret, projected, ...), so the chart never sees the values. */}}
{{- define "x-monorepo.overlayEnabled" -}}
{{- if .Values.configOverlay.volume -}}true{{- end -}}
{{- end -}}

{{/* Fixed mount directory; deliberately not under /etc/x-monorepo, where the config volume is mounted. */}}
{{- define "x-monorepo.overlayDir" -}}/etc/x-monorepo-overlay{{- end -}}

{{/* Env every app container gets: the config file, the overlay when there is one, then the caller's extras. */}}
{{- define "x-monorepo.commonEnv" -}}
env:
  - name: APP_CONFIG
    value: /etc/x-monorepo/config.yaml
{{- if include "x-monorepo.overlayEnabled" .root }}
  {{- include "x-monorepo.overlayEnv" .root | nindent 2 }}
{{- end }}
{{- with .extra }}
{{ toYaml . | indent 2 }}
{{- end }}
{{- end -}}

{{- define "x-monorepo.overlayEnv" -}}
- name: APP_CONFIG_OVERLAY
  value: {{ printf "%s/%s" (include "x-monorepo.overlayDir" .) .Values.configOverlay.fileName }}
{{- end -}}

{{- define "x-monorepo.configVolume" -}}
volumes:
  - name: config
    configMap:
      name: {{ include "x-monorepo.fullname" . }}
{{- if include "x-monorepo.overlayEnabled" . }}
  {{- include "x-monorepo.overlayVolume" . | nindent 2 }}
{{- end }}
{{- end -}}

{{- define "x-monorepo.configMount" -}}
volumeMounts:
  - name: config
    mountPath: /etc/x-monorepo
    readOnly: true
{{- if include "x-monorepo.overlayEnabled" . }}
  {{- include "x-monorepo.overlayMount" . | nindent 2 }}
{{- end }}
{{- end -}}

{{/* The overlay volume / mount as list items (callers check overlayEnabled first). The migrate hook uses them without the config volume. */}}
{{- define "x-monorepo.overlayVolume" -}}
{{- toYaml (list (merge (dict "name" "config-overlay") .Values.configOverlay.volume)) -}}
{{- end -}}

{{- define "x-monorepo.overlayMount" -}}
- name: config-overlay
  mountPath: {{ include "x-monorepo.overlayDir" . }}
  readOnly: true
{{- end -}}

{{/* Roll pods when the config changes. The overlay is not here: the chart cannot see its content, so a rotated
     secret takes effect through a rollout restart (docs/operations.md). */}}
{{- define "x-monorepo.checksums" -}}
checksum/config: {{ toYaml .Values.config | sha256sum }}
{{- end -}}

{{/* Derived shutdown numbers for rpc. Validation lives here so every consumer agrees. */}}
{{- define "x-monorepo.rpc.terminationGracePeriodSeconds" -}}
{{- $s := .Values.rpc.shutdown -}}
{{- if lt (int $s.delaySeconds) (int .Values.rpc.readiness.periodSeconds) -}}
{{- fail (printf "rpc.shutdown.delaySeconds (%d) must be >= rpc.readiness.periodSeconds (%d): endpoints must see the 503 before the listener closes" (int $s.delaySeconds) (int .Values.rpc.readiness.periodSeconds)) -}}
{{- end -}}
{{- add (int $s.delaySeconds) (int $s.timeoutSeconds) (int $s.graceMarginSeconds) -}}
{{- end -}}

{{- define "x-monorepo.worker.terminationGracePeriodSeconds" -}}
{{- $t := int .Values.worker.terminationGracePeriodSeconds -}}
{{- if lt $t 19 -}}
{{- fail (printf "worker.terminationGracePeriodSeconds (%d) must be > 18: 8s handler drain + 10s router close" $t) -}}
{{- end -}}
{{- $t -}}
{{- end -}}

{{/* Refuse values that would otherwise be silently ignored with a changed meaning. `secrets` was removed in 0.4.0 (#627).
     console was removed in 0.3.88 (#597):
     with networkPolicy on and an empty networkPolicy.rpc.ingressFrom, the rpc policy used to admit only the console pods and
     would now admit any source. Only console.enabled is checked; other console.* keys are ignored as before. values.yaml
     has no console key, so .Values.console.enabled alone would be a nil pointer: default dict first (dig rejects .Values, which is not a plain map). */}}
{{- define "x-monorepo.validate" -}}
{{- if hasKey .Values "secrets" -}}
{{- fail "secrets.*: removed in chart 0.4.0 (postgresUrl, redisUrl, apiKeys, jwtHs256Secret, existingSecret). The chart no longer creates or reads a Secret; secret keys reach the pods as the config overlay (configOverlay, see docs/operations.md). Remove `secrets` from your values: left as is, the pods would start without a Postgres URL." -}}
{{- end -}}
{{- if include "x-monorepo.overlayEnabled" . -}}
{{- if or .Values.serviceAccount.create (not .Values.serviceAccount.name) -}}
{{- fail "configOverlay.volume is set, so serviceAccount.create must be false and serviceAccount.name must name a ServiceAccount you created beforehand: the migrate pre-install hook runs before any ServiceAccount this chart would create exists, and the CSI provider authenticates to the cloud as the pod's ServiceAccount, so the hook pod would get no cloud identity. Every workload (migrate hook included) runs as that ServiceAccount." -}}
{{- end -}}
{{- /* Upgrading from chart <= 0.3.x: that chart created the ServiceAccount (named serviceAccount.name, else the fullname) as part of
       the release. Pointing serviceAccount.name at it now would have Helm delete it at the end of the upgrade (it is no longer in the
       manifest), taking the pods' cloud identity with it. `lookup` sees the live object only against a real cluster (empty under
       `helm template` and --dry-run=client), so this guards `helm install|upgrade`, not an offline render. */ -}}
{{- $sa := lookup "v1" "ServiceAccount" .Release.Namespace .Values.serviceAccount.name -}}
{{- if and $sa (eq (dig "metadata" "annotations" "meta.helm.sh/release-name" "" $sa) .Release.Name) -}}
{{- fail (printf "serviceAccount.name %q is a ServiceAccount that release %q created in an earlier revision: it is not in this chart's manifest, so Helm would delete it at the end of this upgrade. Create a ServiceAccount under another name and set serviceAccount.name to that." .Values.serviceAccount.name .Release.Name) -}}
{{- end -}}
{{- if hasKey .Values.configOverlay.volume "name" -}}
{{- fail "configOverlay.volume must not set `name`: the chart names the volume itself (config-overlay)." -}}
{{- end -}}
{{- if or (not .Values.configOverlay.fileName) (contains "/" .Values.configOverlay.fileName) -}}
{{- fail "configOverlay.fileName must be a plain, non-empty file name (no `/`): it is the file inside the overlay mount that APP_CONFIG_OVERLAY points at." -}}
{{- end -}}
{{- end -}}
{{- if (.Values.console | default dict).enabled -}}
{{- fail "console.enabled: the web console was removed in chart 0.3.88 (#597) and this chart no longer deploys it. Remove console.enabled from your values. If networkPolicy.enabled is true, first list the allowed sources in networkPolicy.rpc.ingressFrom: an empty list admits any source to rpc." -}}
{{- end -}}
{{- end -}}
