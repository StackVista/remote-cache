{{- define "remote-cache.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "remote-cache.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else if contains (include "remote-cache.name" .) .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name (include "remote-cache.name" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "remote-cache.labels" -}}
app.kubernetes.io/name: {{ include "remote-cache.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "remote-cache.selectorLabels" -}}
app.kubernetes.io/name: {{ include "remote-cache.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "remote-cache.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "remote-cache.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "remote-cache.usersSecretName" -}}
{{- if and .Values.users.existingSecret .Values.users.inline -}}
{{- fail "users.existingSecret and users.inline are mutually exclusive; set exactly one" -}}
{{- end -}}
{{- if .Values.users.existingSecret -}}
{{- .Values.users.existingSecret -}}
{{- else if .Values.users.inline -}}
{{- printf "%s-users" (include "remote-cache.fullname" .) -}}
{{- else -}}
{{- fail "one of users.existingSecret or users.inline must be set" -}}
{{- end -}}
{{- end -}}

{{- define "remote-cache.usersSecretKey" -}}
{{- default "users.yaml" .Values.users.existingSecretKey -}}
{{- end -}}

{{- define "remote-cache.podTemplate" -}}
metadata:
  labels:
    {{- include "remote-cache.selectorLabels" . | nindent 4 }}
    {{- with .Values.podLabels }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
  {{- with .Values.podAnnotations }}
  annotations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
spec:
  serviceAccountName: {{ include "remote-cache.serviceAccountName" . }}
  {{- with .Values.imagePullSecrets }}
  imagePullSecrets:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with .Values.affinity }}
  affinity:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with .Values.tolerations }}
  tolerations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    runAsGroup: 65532
    fsGroup: 65532
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: remote-cache
      image: "{{ .Values.image.repository }}{{ if .Values.image.digest }}@{{ .Values.image.digest }}{{ else }}:{{ .Values.image.tag | default .Chart.AppVersion }}{{ end }}"
      imagePullPolicy: {{ .Values.image.pullPolicy }}
      securityContext:
        readOnlyRootFilesystem: true
        allowPrivilegeEscalation: false
        capabilities:
          drop:
            - ALL
      ports:
        - name: http
          containerPort: 3000
          protocol: TCP
      env:
        - name: LISTEN_ADDR
          value: ":3000"
        - name: STORAGE_BACKEND
          value: {{ .Values.storage.backend | quote }}
        - name: USERS_CONFIG_FILE
          value: /etc/remote-cache/{{ include "remote-cache.usersSecretKey" . }}
        - name: SPOOL_DIR
          value: /var/spool/remote-cache
        {{- with .Values.bazel.maxBlobBytes }}
        - name: BAZEL_MAX_BLOB_BYTES
          value: {{ . | int64 | quote }}
        {{- end }}
        {{- with .Values.bazel.maxActionResultBytes }}
        - name: BAZEL_MAX_ACTION_RESULT_BYTES
          value: {{ . | int64 | quote }}
        {{- end }}
        {{- with .Values.bazel.maxSpoolBytes }}
        - name: BAZEL_MAX_SPOOL_BYTES
          value: {{ . | int64 | quote }}
        {{- end }}
        {{- with .Values.bazel.maxSpoolBytesPerUser }}
        - name: BAZEL_MAX_SPOOL_BYTES_PER_USER
          value: {{ . | int64 | quote }}
        {{- end }}
        {{- with .Values.nx.maxArtifactBytes }}
        - name: NX_MAX_ARTIFACT_BYTES
          value: {{ . | int64 | quote }}
        {{- end }}
        {{- with .Values.bazel.uploadMaxDuration }}
        - name: BAZEL_UPLOAD_MAX_DURATION
          value: {{ . | quote }}
        {{- end }}
        {{- with .Values.bazel.uploadIdleTimeout }}
        - name: BAZEL_UPLOAD_IDLE_TIMEOUT
          value: {{ . | quote }}
        {{- end }}
        {{- if eq .Values.storage.backend "s3" }}
        - name: S3_BUCKET
          value: {{ required "storage.s3.bucket is required when storage.backend=s3" .Values.storage.s3.bucket | quote }}
        {{- with .Values.storage.s3.prefix }}
        - name: S3_PREFIX
          value: {{ . | quote }}
        {{- end }}
        {{- with .Values.storage.s3.region }}
        - name: AWS_REGION
          value: {{ . | quote }}
        {{- end }}
        {{- end }}
        {{- if eq .Values.storage.backend "disk" }}
        - name: CACHE_DIR
          value: /var/lib/remote-cache
        - name: CACHE_MAX_BYTES
          value: {{ include "remote-cache.diskBackendMaxBytes" . | quote }}
        {{- end }}
        {{- if .Values.diskTier.enabled }}
        - name: DISK_CACHE_DIR
          value: /var/cache/remote-cache
        - name: DISK_CACHE_MAX_BYTES
          value: {{ include "remote-cache.diskTierMaxBytes" . | quote }}
        {{- end }}
        {{- with .Values.extraEnv }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
      volumeMounts:
        - name: users
          mountPath: /etc/remote-cache
          readOnly: true
        - name: spool
          mountPath: /var/spool/remote-cache
        {{- if eq .Values.storage.backend "disk" }}
        - name: data
          mountPath: /var/lib/remote-cache
        {{- end }}
        {{- if .Values.diskTier.enabled }}
        - name: disk-tier
          mountPath: /var/cache/remote-cache
        {{- end }}
      livenessProbe:
        httpGet:
          path: /health
          port: http
        initialDelaySeconds: 3
        periodSeconds: 10
      readinessProbe:
        httpGet:
          path: /health
          port: http
        initialDelaySeconds: 1
        periodSeconds: 5
      resources:
        {{- toYaml .Values.resources | nindent 8 }}
  volumes:
    - name: users
      secret:
        secretName: {{ include "remote-cache.usersSecretName" . }}
        items:
          - key: {{ include "remote-cache.usersSecretKey" . }}
            path: {{ include "remote-cache.usersSecretKey" . }}
    - name: spool
      emptyDir:
        sizeLimit: {{ .Values.bazel.spool.sizeLimit | quote }}
{{- end -}}

{{- define "remote-cache.quantityBytes" -}}
{{- $q := toString . -}}
{{- $num := regexFind "^[0-9]+" $q -}}
{{- $unit := trimPrefix $num $q -}}
{{- $units := dict "" 1 "Ki" 1024 "Mi" 1048576 "Gi" 1073741824 "Ti" 1099511627776 "k" 1000 "K" 1000 "M" 1000000 "G" 1000000000 "T" 1000000000000 -}}
{{- if or (eq $num "") (not (hasKey $units $unit)) -}}
{{- fail (printf "volume size %q is not a whole number with an optional Ki/Mi/Gi/Ti/K/M/G/T suffix" $q) -}}
{{- end -}}
{{- mul ($num | int64) (get $units $unit | int64) -}}
{{- end -}}

{{- define "remote-cache.checkedMaxBytes" -}}
{{- $max := .max | int64 -}}
{{- if le $max 0 -}}
{{- fail (printf "%s must be set (> 0)" .name) -}}
{{- end -}}
{{- $limit := div (mul (include "remote-cache.quantityBytes" .size | int64) 9) 10 -}}
{{- if gt $max $limit -}}
{{- fail (printf "%s (%d) must not exceed 90%% of the volume size %s (%d bytes): the volume also holds filesystem overhead and files being written" .name $max .size $limit) -}}
{{- end -}}
{{- $max -}}
{{- end -}}

{{- define "remote-cache.diskTierMaxBytes" -}}
{{- include "remote-cache.checkedMaxBytes" (dict "name" "diskTier.maxBytes" "max" .Values.diskTier.maxBytes "size" .Values.diskTier.size) -}}
{{- end -}}

{{- define "remote-cache.diskBackendMaxBytes" -}}
{{- if .Values.diskTier.enabled -}}
{{- fail "storage.backend=disk keeps everything on its own volume; diskTier.enabled is for the s3 backend" -}}
{{- end -}}
{{- if gt (int .Values.replicas) 1 -}}
{{- fail "storage.backend=disk is one volume; replicas must be 1" -}}
{{- end -}}
{{- include "remote-cache.checkedMaxBytes" (dict "name" "storage.disk.maxBytes" "max" .Values.storage.disk.maxBytes "size" .Values.storage.disk.size) -}}
{{- end -}}

{{- define "remote-cache.statefulWorkload" -}}
{{- if or .Values.diskTier.enabled (eq .Values.storage.backend "disk") -}}true{{- end -}}
{{- end -}}
