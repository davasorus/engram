# End-to-end smoke test for a running engram instance. Mirrors the old
# scripts/smoke.sh: health -> write -> read -> semantic search -> keyword
# search -> backlinks -> reembed -> delete.
#
#   hurl --test --variable base=http://127.0.0.1:8088 tests/smoke.hurl
#   hurl --test --variable base=http://host:8088 \
#     --variable token=secret tests/smoke.hurl

GET {{base}}/api/health
HTTP 200
[Asserts]
jsonpath "$.status" == "ok"

GET {{base}}/api/stats
Authorization: Bearer {{token}}
HTTP 200
[Asserts]
jsonpath "$.notes_missing_vector" isInteger

POST {{base}}/api/notes
Authorization: Bearer {{token}}
Content-Type: application/json
{
  "title": "Smoke Test Note",
  "body": "engram smoke test: pg_dump WAL archiving [[Smoke Link Target]]",
  "tags": ["smoke", "source:agent"]
}
HTTP 200
[Captures]
note_id: jsonpath "$.id"
[Asserts]
jsonpath "$.id" == "smoke-test-note"

GET {{base}}/api/notes/{{note_id}}
Authorization: Bearer {{token}}
HTTP 200
[Asserts]
jsonpath "$.title" == "Smoke Test Note"

GET {{base}}/api/search?q=postgres+backup+archiving&limit=3
Authorization: Bearer {{token}}
HTTP 200
[Asserts]
jsonpath "$[0].kind" isString
jsonpath "$[*].note.id" contains "smoke-test-note"

GET {{base}}/api/search?q=pg_dump&kind=keyword
Authorization: Bearer {{token}}
HTTP 200
[Asserts]
jsonpath "$[*].note.id" contains "smoke-test-note"

POST {{base}}/api/notes
Authorization: Bearer {{token}}
Content-Type: application/json
{"title": "Smoke Link Target", "body": "target of the smoke link"}
HTTP 200

GET {{base}}/api/notes/smoke-link-target/links
Authorization: Bearer {{token}}
HTTP 200
[Asserts]
jsonpath "$[*].id" contains "smoke-test-note"

POST {{base}}/api/reembed
Authorization: Bearer {{token}}
HTTP 200
[Asserts]
jsonpath "$.reembedded" isInteger

DELETE {{base}}/api/notes/{{note_id}}
Authorization: Bearer {{token}}
HTTP 200

DELETE {{base}}/api/notes/smoke-link-target
Authorization: Bearer {{token}}
HTTP 200

GET {{base}}/api/health
HTTP 200
[Asserts]
jsonpath "$.status" == "ok"