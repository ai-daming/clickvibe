package review

// VerdictJSONSchema is the readable JSON schema for the reviewer's terminal
// structured output. It mirrors review.Parse: only the decision enum, the
// reviewed HEAD baseline and a nonempty summary are required; every other
// field stays optional so parsers keep accepting legacy bare-JSON verdicts.
// summary and decisionBrief remain natural-language Markdown strings.
const VerdictJSONSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["decision", "baseline", "summary"],
  "properties": {
    "decision": {
      "type": "string",
      "enum": ["APPROVE", "CHANGES_REQUIRED", "WAIT"],
      "description": "Final review verdict."
    },
    "baseline": {
      "type": "string",
      "minLength": 1,
      "description": "Reviewed candidate HEAD SHA."
    },
    "summary": {
      "type": "string",
      "minLength": 1,
      "description": "Full two-layer Chinese Markdown review report."
    },
    "decisionBrief": {
      "type": "string",
      "description": "Concise Chinese user-facing verdict brief."
    },
    "breakerState": {
      "type": "string",
      "description": "Design circuit-breaker state observed in this review: NORMAL when untripped, DESIGN_TRIPPED when active; may be reported on any verdict."
    },
    "scopeAudit": {
      "type": "string",
      "description": "Scope audit outcome observed in this review, such as COMPLETE, INCOMPLETE or NOT_REQUIRED; may be reported on any verdict."
    },
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["summary"],
        "properties": {
          "summary": {"type": "string"},
          "path": {"type": "string", "description": "Repository-relative path."},
          "line": {"type": "integer", "minimum": 1, "description": "Right side of the diff at the reviewed HEAD."}
        }
      }
    },
    "structuredFindings": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["summary"],
        "properties": {
          "severity": {"type": "string"},
          "summary": {"type": "string"},
          "blocking": {"type": "boolean"}
        }
      }
    },
    "verification": {
      "type": "array",
      "items": {"type": "string", "description": "Command or CI check paired with its actual result."}
    },
    "manual_evidence": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "name": {"type": "string"},
          "candidate_sha": {"type": "string"},
          "command": {"type": "string"},
          "result": {"type": "string"},
          "evidence_url": {"type": "string"}
        }
      }
    }
  }
}`
