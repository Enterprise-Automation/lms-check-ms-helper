# check-ms-helper

The shared runtime for the `lms-check-*-ms` services. A check service registers
one or more checks and calls `RegisterChecks`; this library decides which to
run, adapts its result to the verdict contract the LMS grades on, writes that
verdict to **stdout**, and optionally POSTs it to a callback.

Note the module path is `github.com/Enterprise-Automation/check-ms-helper` —
**without** the `lms-` prefix the repository carries.

## Usage

```go
package main

import (
    checks "github.com/Enterprise-Automation/check-ms-helper"
    "github.com/Enterprise-Automation/lms-check-example-ms/handlers"
)

func main() {
    checks.NewCheck("disks", handlers.Disks)
    checks.RegisterChecks()
}
```

## What a check returns

A check is a `func() map[string]interface{}`. The map must carry a `result`:

| `result` | Meaning |
|---|---|
| `true` / `false` | passed / failed |
| an HTTP-style status code | 2xx passes, anything else fails |

An `error` or `message` string, if present, becomes the verdict's `message` —
this is the text a student sees, so point at *what* to find out, never at the
command that does it.

Any other keys are preserved on **stderr** for diagnostics. They are not graded.

## What the library emits

**stdout carries the verdict and nothing else**, so a caller can parse it
directly:

```json
{"checks":[{"name":"disks","passed":false,"message":"no VM named \"lab-01\""}]}
```

This is the same shape `lms-task-service` already parses for in-lab checks, so
an external check is indistinguishable from an in-lab one to the grader.

**stderr carries everything human-readable** — registration, progress, the
handler's full output, and delivery errors. Nothing on stderr is part of the
contract, and a stray line there can never corrupt a verdict.

## Configuration

| Variable | Required | Meaning |
|---|---|---|
| `CHECK_ACTION` | **yes** | which registered check to run |
| `CHECK_CALLBACK_URL` | no | if set, the verdict is POSTed here as well |

Individual checks take their own `CHECK_*` variables; see each service.

## Exit status

`0` only when a check ran and its verdict was produced (and delivered, if a
callback was configured). A **failing check still exits 0** — a failed check is
a result, not an error.

Non-zero when the check could not be run or its verdict could not be delivered:

- `CHECK_ACTION` names no registered check, or is unset. **No verdict is
  written** in this case, deliberately: a misconfigured action is an error
  state, not a student failure, and fabricating `passed: false` would be
  recorded as the student failing a check by that name.
- the handler returned no usable `result`, or something that cannot be encoded
- the callback POST failed or answered non-2xx — note the verdict is already on
  stdout by then, so a correct result is never discarded because delivery failed

The callback POST is bounded by a 30s timeout.
