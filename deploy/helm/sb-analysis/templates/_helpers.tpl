{{- define "sba.fullname" -}}
{{- .Release.Name | trunc 50 | trimSuffix "-" -}}
{{- end -}}

{{- define "sba.labels" -}}
app.kubernetes.io/name: sb-analysis
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end -}}

{{- define "sba.selector" -}}
app.kubernetes.io/name: sb-analysis
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .name }}
{{- end -}}

{{- define "sba.serviceAccountName" -}}
{{- .Values.serviceAccount.name | default (include "sba.fullname" .) -}}
{{- end -}}

{{/* The image of a component: the media image for media workers. */}}
{{- define "sba.image" -}}
{{- $img := ternary .root.Values.mediaImage .root.Values.image (default false .media) -}}
{{- printf "%s:%s" $img.repository ($img.tag | default .root.Chart.AppVersion) -}}
{{- end -}}

{{- define "sba.pullPolicy" -}}
{{- $img := ternary .root.Values.mediaImage .root.Values.image (default false .media) -}}
{{- $img.pullPolicy -}}
{{- end -}}

{{/* Variables shared by every container: the config file, then each
credential read from its secret, key by key. */}}
{{- define "sba.env" -}}
- name: SB_ANALYSIS_CONFIG
  value: /etc/sb-analysis/config.yaml
{{- if .Values.platformCredentials.enabled }}
{{- range $name, $key := .Values.platformCredentials.env }}
- name: {{ $name }}
  valueFrom:
    secretKeyRef: {name: {{ $.Values.platformCredentials.secret }}, key: {{ $key }}}
{{- end }}
{{- if .Values.faces.enabled }}
{{- /* The face crops' bucket (REQ-028). Optional: without it the pods
still start, and the media worker says so and finds no faces. */}}
- name: SB_ANALYSIS_ANALYSIS__FACES__BUCKET
  valueFrom:
    secretKeyRef: {name: {{ .Values.platformCredentials.secret }}, key: {{ .Values.faces.bucketKey | default "S3_BUCKET_FACES" }}, optional: true}
{{- end }}
{{- /* The key of erased accounts' hashes (D-098). Optional: without it the
pods start, and account erasures wait (sb_analysis_erasures_pending). */}}
- name: SB_ANALYSIS_ANALYSIS__ERASURE__HASH_KEY
  valueFrom:
    secretKeyRef: {name: {{ .Values.platformCredentials.secret }}, key: {{ .Values.erasure.hashKey | default "ANALYSIS_ERASURE_HASH_KEY" }}, optional: true}
{{- end }}
{{- if .Values.aiProvider.enabled }}
- name: SB_ANALYSIS_ANALYSIS__PROVIDERS__{{ .Values.aiProvider.provider | upper }}__API_KEY
  valueFrom:
    secretKeyRef: {name: {{ .Values.aiProvider.secret }}, key: {{ .Values.aiProvider.key }}}
{{- end }}
{{- range .Values.providerSecrets }}
- name: SB_ANALYSIS_ANALYSIS__PROVIDERS__{{ required "providerSecrets: each needs a provider" .provider | upper }}__API_KEY
  valueFrom:
    secretKeyRef: {name: {{ required "providerSecrets: each needs a secret" .secret }}, key: {{ .key | default "API_KEY" }}, optional: true}
{{- end }}
{{- end -}}

{{- define "sba.envFrom" -}}
{{- if .Values.secretEnv.existingSecret }}
envFrom:
  - secretRef:
      name: {{ .Values.secretEnv.existingSecret }}
{{- end }}
{{- end -}}

{{- define "sba.volumeMounts" -}}
- name: config
  mountPath: /etc/sb-analysis
  readOnly: true
{{- if and .Values.platformCredentials.enabled .Values.platformCredentials.files }}
- name: certs
  mountPath: /etc/sb-analysis-certs
  readOnly: true
{{- end }}
- name: tmp
  mountPath: /tmp
{{- end -}}

{{/* Where a server's pods may run: its nodeSelector and tolerations, when set. */}}
{{- define "sba.placement" -}}
{{- with .nodeSelector }}
nodeSelector: {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .tolerations }}
tolerations: {{- toYaml . | nindent 2 }}
{{- end }}
{{- end -}}

{{/* A component's volumes: dict "root" and "c" (the component). */}}
{{- define "sba.volumes" -}}
{{- include "sba.volumesFor" (dict "root" .root "configMap" (printf "%s-config" (include "sba.fullname" .root)) "tmpSizeLimit" .c.tmpSizeLimit) -}}
{{- end -}}

{{- define "sba.hookVolumes" -}}
{{- include "sba.volumesFor" (dict "root" . "configMap" (printf "%s-hook-config" (include "sba.fullname" .))) -}}
{{- end -}}

{{- define "sba.volumesFor" -}}
{{- $pc := .root.Values.platformCredentials -}}
- name: config
  configMap:
    name: {{ .configMap }}
{{- if and $pc.enabled $pc.files }}
- name: certs
  secret:
    secretName: {{ $pc.secret }}
    defaultMode: 0440
    items:
      {{- range $key, $file := $pc.files }}
      - {key: {{ $key }}, path: {{ $file }}}
      {{- end }}
{{- end }}
- name: tmp
  {{- if .tmpSizeLimit }}
  emptyDir: {sizeLimit: {{ .tmpSizeLimit }}}
  {{- else }}
  emptyDir: {}
  {{- end }}
{{- end -}}
