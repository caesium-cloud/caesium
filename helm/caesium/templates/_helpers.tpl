{{/* Expand the name of the chart. */}}
{{- define "caesium.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Create a default fully qualified app name. */}}
{{- define "caesium.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/* Chart label value. */}}
{{- define "caesium.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Common labels. */}}
{{- define "caesium.labels" -}}
helm.sh/chart: {{ include "caesium.chart" . }}
{{ include "caesium.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/* Labels used by selector objects. */}}
{{- define "caesium.selectorLabels" -}}
app.kubernetes.io/name: {{ include "caesium.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/* Service account name. */}}
{{- define "caesium.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "caesium.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/* Headless service name. */}}
{{- define "caesium.headlessServiceName" -}}
{{- printf "%s-headless" (include "caesium.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{/*
Render a container image reference with optional global/per-image registry and digest.
Usage:
  include "caesium.image" (dict "global" .Values.global "image" .Values.image "defaultTag" .Chart.AppVersion)
Precedence:
  registry: global.imageRegistry overrides image.registry; omitted when both are empty.
  reference: image.digest (repo@digest) overrides image.tag (repo:tag).
*/}}
{{- define "caesium.image" -}}
{{- $global := .global | default dict -}}
{{- $image := .image | default dict -}}
{{- $registry := trimSuffix "/" (default ($image.registry | default "") ($global.imageRegistry | default "")) -}}
{{- $repo := $image.repository -}}
{{- if $registry -}}
{{- $repo = printf "%s/%s" $registry $repo -}}
{{- end -}}
{{- if $image.digest -}}
{{- printf "%s@%s" $repo $image.digest -}}
{{- else -}}
{{- $tag := default (.defaultTag | default "") ($image.tag | default "") -}}
{{- if $tag -}}
{{- printf "%s:%s" $repo (toString $tag) -}}
{{- else -}}
{{- $repo -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Render merged imagePullSecrets from global.imagePullSecrets and imagePullSecrets.
Accepts either {name: secret-name} mappings or plain secret-name strings.
*/}}
{{- define "caesium.imagePullSecrets" -}}
{{- $secrets := list -}}
{{- range (concat ((.Values.global | default dict).imagePullSecrets | default list) (.Values.imagePullSecrets | default list)) -}}
{{- if kindIs "map" . -}}
{{- $secrets = append $secrets . -}}
{{- else -}}
{{- $secrets = append $secrets (dict "name" (toString .)) -}}
{{- end -}}
{{- end -}}
{{- if $secrets -}}
imagePullSecrets:
{{- toYaml $secrets | nindent 2 }}
{{- end -}}
{{- end }}

{{/* Peer discovery config map name. */}}
{{- define "caesium.peerConfigName" -}}
{{- printf "%s-peer-discovery" (include "caesium.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end }}
