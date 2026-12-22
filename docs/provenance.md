# Provenance

Every file or behavior that comes from another project is listed here.

| File in this repository | Source repository and commit | Source path | License | What changed |
| --- | --- | --- | --- | --- |
| `internal/httpx/client.go`, `request.go`, `family.go` | `atlassian/terraform-provider-atlassian-operations` v2.0.6 (`eb15128c`) | `internal/httpClient/request.go`, `internal/httpClient/response.go`, `internal/httpClient/httpClientHelpers/helpers.go` | Apache-2.0 (the files have no license header) | Re-implemented, not copied: the request and response types, Basic auth for JSM Operations and the site APIs, Bearer auth for the Admin API, and the API base paths. Changed: one shared client, a context on every call, typed errors, no retry of an answer that does not decode, explicit retry defaults and nothing logged to the console. Retries use the standard library instead of `go-retryablehttp`. |
| `internal/httpx/page.go` (`OffsetSize`, `PageInfo`) | `atlassian/terraform-provider-atlassian-operations` v2.0.6 (`eb15128c`) | `internal/dto/list_response.go`; `internal/provider/team_resource.go` | Apache-2.0 (no header); MPL-2.0 (header) | Only the API shapes: JSM Operations lists (`values`, `links.next`) and Teams member paging (a `{"first", "after"}` body answered with `pageInfo`). Re-implemented; nothing from the MPL-headed file is copied. |
| `internal/schedules/legacy_zones.go` | [`rails/rails` v8.1.4.1](https://github.com/rails/rails/blob/v8.1.4.1/activesupport/lib/active_support/values/time_zone.rb) | `activesupport/lib/active_support/values/time_zone.rb` (`ActiveSupport::TimeZone::MAPPING`) | [MIT](https://github.com/rails/rails/blob/v8.1.4.1/activesupport/MIT-LICENSE) | The 152 display names and IANA identifiers form a Go map. A loadable IANA name takes precedence over a display name. |

## Active Support license

```text
Copyright (c) David Heinemeier Hansson

Permission is hereby granted, free of charge, to any person obtaining
a copy of this software and associated documentation files (the
"Software"), to deal in the Software without restriction, including
without limitation the rights to use, copy, modify, merge, publish,
distribute, sublicense, and/or sell copies of the Software, and to
permit persons to whom the Software is furnished to do so, subject to
the following conditions:

The above copyright notice and this permission notice shall be
included in all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF
MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND
NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE
LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION
OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION
WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
```
