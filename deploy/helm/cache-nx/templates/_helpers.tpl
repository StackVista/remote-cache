{{/*
Common naming helpers.
*/}}
{{- define "cache-nx.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "cache-nx.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name (include "cache-nx.name" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "cache-nx.labels" -}}
app.kubernetes.io/name: {{ include "cache-nx.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "cache-nx.selectorLabels" -}}
app.kubernetes.io/name: {{ include "cache-nx.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "cache-nx.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "cache-nx.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "cache-nx.usersSecretName" -}}
{{- if .Values.users.existingSecret -}}
{{- .Values.users.existingSecret -}}
{{- else -}}
{{- printf "%s-users" (include "cache-nx.fullname" .) -}}
{{- end -}}
{{- end -}}

{{- define "cache-nx.usersSecretKey" -}}
{{- default "users.yaml" .Values.users.existingSecretKey -}}
{{- end -}}
