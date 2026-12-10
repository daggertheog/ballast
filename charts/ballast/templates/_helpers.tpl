{{- define "ballast.name" -}}ballast{{- end -}}
{{- define "ballast.labels" -}}
app.kubernetes.io/name: ballast
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end -}}
{{- define "ballast.secretName" -}}
{{- if .Values.anthropic.existingSecret -}}{{ .Values.anthropic.existingSecret }}{{- else -}}{{ .Release.Name }}-anthropic{{- end -}}
{{- end -}}
{{- define "ballast.namespaces" -}}
{{- $ns := dict -}}
{{- range .Values.services }}{{- $_ := set $ns .namespace true -}}{{- end -}}
{{- keys $ns | sortAlpha | join "," -}}
{{- end -}}
