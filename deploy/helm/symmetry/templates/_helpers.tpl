{{/*
Chart name and full name. Both stay within the 63-character Kubernetes label limit.
*/}}
{{- define "symmetry.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "symmetry.fullname" -}}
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

{{- define "symmetry.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "symmetry.labels" -}}
helm.sh/chart: {{ include "symmetry.chart" . }}
{{ include "symmetry.selectorLabels" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}

{{- define "symmetry.selectorLabels" -}}
app.kubernetes.io/name: {{ include "symmetry.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "symmetry.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "symmetry.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "symmetry.image" -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) }}
{{- end }}

{{/*
Headless Service DNS name every replica resolves through DNSCluster. All pods must share
the release's node basename, which is why clustering.nodeName exists.
*/}}
{{- define "symmetry.clusterQuery" -}}
{{- if .Values.clustering.query }}
{{- .Values.clustering.query }}
{{- else }}
{{- printf "%s-headless.%s.svc.cluster.local" (include "symmetry.fullname" .) .Release.Namespace }}
{{- end }}
{{- end }}

{{/*
Fail closed on combinations Kubernetes or the control release would silently misbehave on.
*/}}
{{- define "symmetry.validate" -}}
{{- if not .Values.secrets.existingSecret }}
{{- fail "secrets.existingSecret is required; the chart never accepts inline secrets" }}
{{- end }}
{{- if .Values.clustering.enabled }}
{{- if not .Values.secrets.releaseCookie }}
{{- fail "clustering.enabled requires secrets.releaseCookie so every replica shares one Erlang cookie" }}
{{- end }}
{{- end }}
{{- if and .Values.config.database.caSecretName (not .Values.config.database.sslCaFile) }}
{{- fail "config.database.caSecretName requires config.database.sslCaFile to name the in-pod CA bundle path" }}
{{- end }}
{{- if and .Values.ingress.enabled (not .Values.ingress.hosts) }}
{{- fail "ingress.enabled requires ingress.hosts" }}
{{- end }}
{{- range .Values.sidecars }}
{{- if ne .restartPolicy "Always" }}
{{- fail (printf "sidecars[%s].restartPolicy must be Always; native sidecars must terminate with the pod" .name) }}
{{- end }}
{{- end }}
{{- end }}

{{/*
One env entry: a Secret-key reference when secretKey is set, otherwise the literal value.
*/}}
{{- define "symmetry.env" -}}
{{- if .secretKey }}
- name: {{ .name }}
  valueFrom:
    secretKeyRef:
      name: {{ .secretName }}
      key: {{ .secretKey }}
{{- else }}
- name: {{ .name }}
  value: {{ .value | quote }}
{{- end }}
{{- end }}

{{/*
The single home for control-plane environment variables. The Deployment and the
pre-install/pre-upgrade migration Job both include this template, so they cannot drift.
*/}}
{{- define "symmetry.controlEnv" -}}
{{- $config := .Values.config }}
{{- $database := $config.database }}
{{- $secrets := .Values.secrets }}
{{- $host := $config.phxHost }}
{{- if and (not $host) $config.publicOrigin }}
{{- $host = (urlParse $config.publicOrigin).host }}
{{- end }}
- name: PHX_SERVER
  value: "true"
- name: PORT
  value: "4000"
- name: PHX_HOST
  value: {{ $host | quote }}
- name: SYMMETRY_PUBLIC_ORIGIN
  value: {{ $config.publicOrigin | quote }}
- name: SYMMETRY_CONTRACTS_DIR
  value: {{ $config.contractsDir | quote }}
- name: POOL_SIZE
  value: {{ $config.poolSize | quote }}
- name: PGHOST
  value: {{ $database.host | quote }}
- name: PGPORT
  value: {{ $database.port | quote }}
- name: PGDATABASE
  value: {{ $database.name | quote }}
- name: PGUSER
  value: {{ $database.user | quote }}
- name: PGSSLMODE
  value: {{ $database.sslMode | quote }}
- name: PGSSLROOTCERT
  value: {{ $database.sslCaFile | quote }}
- name: SYMMETRY_DB_AUTH_PROVIDER
  value: {{ $database.authProvider | quote }}
{{- if eq $database.authProvider "static" }}
{{ include "symmetry.env" (dict "name" "PGPASSWORD" "secretKey" $secrets.databasePassword "secretName" $secrets.existingSecret) }}
{{- end }}
{{- with $database.tokenFile }}
- name: SYMMETRY_DB_TOKEN_FILE
  value: {{ . | quote }}
{{- end }}
{{- with $database.tokenUrl }}
- name: SYMMETRY_DB_TOKEN_URL
  value: {{ . | quote }}
{{- end }}
{{- with $database.azureTenantId }}
- name: SYMMETRY_DB_AZURE_TENANT_ID
  value: {{ . | quote }}
{{- end }}
{{- with $database.azureClientId }}
- name: SYMMETRY_DB_AZURE_CLIENT_ID
  value: {{ . | quote }}
{{- end }}
{{- with $database.azureFederatedTokenFile }}
- name: SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE
  value: {{ . | quote }}
{{- end }}
{{- with $database.azureImdsUrl }}
- name: SYMMETRY_DB_AZURE_IMDS_URL
  value: {{ . | quote }}
{{- end }}
{{- with $database.azureAuthorityUrl }}
- name: SYMMETRY_DB_AZURE_AUTHORITY_URL
  value: {{ . | quote }}
{{- end }}
{{- with $database.awsRegion }}
- name: AWS_REGION
  value: {{ . | quote }}
{{- end }}
{{- with $database.gcpMetadataUrl }}
- name: SYMMETRY_DB_GCP_METADATA_URL
  value: {{ . | quote }}
{{- end }}
{{- with $database.gcpServiceAccount }}
- name: SYMMETRY_DB_GCP_SERVICE_ACCOUNT
  value: {{ . | quote }}
{{- end }}
{{ include "symmetry.env" (dict "name" "SECRET_KEY_BASE" "secretKey" $secrets.secretKeyBase "secretName" $secrets.existingSecret) }}
{{- if $secrets.entraTenantId }}
{{ include "symmetry.env" (dict "name" "ENTRA_TENANT_ID" "secretKey" $secrets.entraTenantId "secretName" $secrets.existingSecret) }}
{{- else }}
- name: ENTRA_TENANT_ID
  value: {{ $config.entra.tenantId | quote }}
{{- end }}
{{- if $secrets.entraClientId }}
{{ include "symmetry.env" (dict "name" "ENTRA_CLIENT_ID" "secretKey" $secrets.entraClientId "secretName" $secrets.existingSecret) }}
{{- else }}
- name: ENTRA_CLIENT_ID
  value: {{ $config.entra.clientId | quote }}
{{- end }}
- name: ENTRA_REQUIRED_GROUP_ID
  value: {{ $config.entra.requiredGroupId | quote }}
- name: ENTRA_ALLOWED_TENANT_IDS
  value: {{ $config.entra.allowedTenantIds | quote }}
- name: ENTRA_JWKS_URL
  value: {{ $config.entra.jwksUrl | quote }}
- name: ENTRA_ISSUER
  value: {{ $config.entra.issuer | quote }}
- name: SYMMETRY_CLOAK_PRIMARY_KEY_ID
  value: {{ $config.cloaking.primaryKeyId | quote }}
{{ include "symmetry.env" (dict "name" "SYMMETRY_CLOAK_PRIMARY_KEY" "secretKey" $secrets.cloakingPrimaryKey "secretName" $secrets.existingSecret) }}
{{- with $secrets.cloakingRetiredKeys }}
{{ include "symmetry.env" (dict "name" "SYMMETRY_CLOAK_RETIRED_KEYS" "secretKey" . "secretName" $secrets.existingSecret) }}
{{- end }}
- name: SYMMETRY_CLOAK_RETIRED_KEY_IDS
  value: {{ $config.cloaking.retiredKeyIds | quote }}
{{- with $config.dreaming.modelUrl }}
- name: SYMMETRY_DREAM_MODEL_URL
  value: {{ . | quote }}
{{- end }}
{{- with $config.dreaming.modelName }}
- name: SYMMETRY_DREAM_MODEL_NAME
  value: {{ . | quote }}
{{- end }}
{{- with $secrets.dreamModelApiKey }}
{{ include "symmetry.env" (dict "name" "SYMMETRY_DREAM_MODEL_API_KEY" "secretKey" . "secretName" $secrets.existingSecret) }}
{{- end }}
- name: SYMMETRY_PR_REVIEW_ENABLED
  value: {{ $config.prReview.enabled | quote }}
{{- with $config.prReview.endpoint }}
- name: SYMMETRY_PR_REVIEW_ENDPOINT
  value: {{ . | quote }}
{{- end }}
{{- with $secrets.prReviewApiKey }}
{{ include "symmetry.env" (dict "name" "SYMMETRY_PR_REVIEW_API_KEY" "secretKey" . "secretName" $secrets.existingSecret) }}
{{- end }}
{{- with $config.prReview.model }}
- name: SYMMETRY_PR_REVIEW_MODEL
  value: {{ . | quote }}
{{- end }}
{{- with $config.prReview.posterActor }}
- name: SYMMETRY_PR_REVIEW_POSTER_ACTOR
  value: {{ . | quote }}
{{- end }}
{{- with $config.prReview.automationActors }}
- name: SYMMETRY_PR_REVIEW_AUTOMATION_ACTORS
  value: {{ . | quote }}
{{- end }}
{{- with $config.prReview.exportableDocs }}
- name: SYMMETRY_PR_REVIEW_EXPORTABLE_DOCS
  value: {{ . | quote }}
{{- end }}
{{- with $secrets.prReviewGithubToken }}
{{ include "symmetry.env" (dict "name" "SYMMETRY_PR_REVIEW_GITHUB_TOKEN" "secretKey" . "secretName" $secrets.existingSecret) }}
{{- end }}
{{- with $config.prReview.githubBaseUrl }}
- name: SYMMETRY_PR_REVIEW_GITHUB_BASE_URL
  value: {{ . | quote }}
{{- end }}
{{- with $secrets.prReviewAzureToken }}
{{ include "symmetry.env" (dict "name" "SYMMETRY_PR_REVIEW_AZURE_TOKEN" "secretKey" . "secretName" $secrets.existingSecret) }}
{{- end }}
{{- with $config.prReview.azureBaseUrl }}
- name: SYMMETRY_PR_REVIEW_AZURE_BASE_URL
  value: {{ . | quote }}
{{- end }}
{{- with $config.prReview.azureOrg }}
- name: SYMMETRY_PR_REVIEW_AZURE_ORG
  value: {{ . | quote }}
{{- end }}
{{- with $config.prReview.azureProject }}
- name: SYMMETRY_PR_REVIEW_AZURE_PROJECT
  value: {{ . | quote }}
{{- end }}
- name: SYMMETRY_WEBHOOK_TRUSTED_PROXIES
  value: {{ $config.webhooks.trustedProxies | quote }}
{{- if .Values.clustering.enabled }}
- name: POD_IP
  valueFrom:
    fieldRef:
      fieldPath: status.podIP
- name: RELEASE_DISTRIBUTION
  value: name
- name: RELEASE_NODE
  value: {{ printf "%s@$(POD_IP)" .Values.clustering.nodeName | quote }}
- name: RELEASE_COOKIE
  valueFrom:
    secretKeyRef:
      name: {{ $secrets.existingSecret }}
      key: {{ $secrets.releaseCookie }}
- name: DNS_CLUSTER_QUERY
  value: {{ include "symmetry.clusterQuery" . | quote }}
- name: ERL_FLAGS
  value: {{ printf "-kernel inet_dist_listen_min %d inet_dist_listen_max %d" (int .Values.clustering.distPort) (int .Values.clustering.distPort) | quote }}
{{- else }}
- name: RELEASE_DISTRIBUTION
  value: none
{{- end }}
{{- end }}

{{- define "symmetry.controlVolumes" -}}
{{- if .Values.config.database.caSecretName }}
- name: postgres-ca
  secret:
    secretName: {{ .Values.config.database.caSecretName }}
    items:
      - key: {{ .Values.config.database.caSecretKey }}
        path: {{ base .Values.config.database.sslCaFile }}
{{- end }}
{{- with .Values.extraVolumes }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{- define "symmetry.controlVolumeMounts" -}}
{{- if .Values.config.database.caSecretName }}
- name: postgres-ca
  mountPath: /etc/symmetry/postgres-ca
  readOnly: true
{{- end }}
{{- with .Values.extraVolumeMounts }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{- define "symmetry.controlInitContainers" -}}
{{- with .Values.sidecars }}
{{ toYaml . }}
{{- end }}
{{- with .Values.extraInitContainers }}
{{ toYaml . }}
{{- end }}
{{- end }}
