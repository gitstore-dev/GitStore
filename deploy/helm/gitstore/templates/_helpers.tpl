{{- define "gitstore.image" -}}
{{ .root.Values.image.registry }}/{{ .name }}:{{ .root.Values.image.tag | default .root.Chart.AppVersion }}
{{- end -}}

{{- define "gitstore.labels" -}}
app.kubernetes.io/name: gitstore
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "gitstore.selector" -}}
app.kubernetes.io/name: gitstore
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "gitstore.pullSecrets" -}}
{{- with .Values.image.pullSecrets }}
imagePullSecrets:
{{- range . }}
  - name: {{ . }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "gitstore.baseConfig" -}}
[git_service]
grpc_port = 50051
data_dir = "/var/lib/gitstore/repos"

[git_service.catalog]
uri = "dns:///{{ .Release.Name }}-catalog:6000"

[api]
roles = ["smart-http", "catalog", "admin"]
graphql_layout = "dedicated"
admin_port = 4000
git_port = 9000
grpc_port = 6000

[api.git_service]
uri = "dns:///{{ .Release.Name }}-git:50051"

[api.authentication.serviceaccount]
issuer = "gitstore"
audience = "gitstore-api"
assertion_audience = "gitstore-api/serviceaccount-token"

[controller]
port = 5001
api_uri = "http://{{ .Release.Name }}-admin:4000/admin/graphql"

[controller.serviceaccount]
name = "{{ .Values.controller.serviceAccountName }}"
uid = {{ .Values.controller.serviceAccountUid | quote }}
key_ref = { kind = "SecretRef", name = "{{ .Values.controller.serviceAccountName }}-signing-key" }
assertion_audience = "gitstore-api/serviceaccount-token"
access_token_audience = "gitstore-api"

[controller.secret_providers.bootstrap]
type = "file"
base_path = "/run/secrets"

[controller.checkpoint]
dir = "/var/lib/gitstore/checkpoints"
{{- end -}}
