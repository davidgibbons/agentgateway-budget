{{- define "agentgateway-budget.name" -}}
{{- default .Release.Name .Values.fullnameOverride | trunc 48 | trimSuffix "-" -}}
{{- end -}}

{{- define "agentgateway-budget.global" -}}
backendRef:
  name: {{ .service }}
  port: 8081
failureMode: {{ .failureMode }}
domain: {{ .domain | quote }}
descriptors:
  - unit: Tokens
    entries:
      - name: {{ .key }}
        expression: {{ printf "((%s) && (%s) in %s) ? (%s) : null" .meteredCEL .identityCEL (toJson .identities) .identityCEL | quote }}
    cost: 'has(llm.cost.total) ? uint(llm.cost.total * 1000000.0 + 0.5) + 2u : 1u'
{{- end -}}

{{- define "agentgateway-budget.config" -}}
{{- dict "domain" .Values.domain "countMode" .Values.countMode "budgets" .Values.budgets "claimMembership" (not (empty .Values.gateway.budgetCEL)) | toJson -}}
{{- end -}}
