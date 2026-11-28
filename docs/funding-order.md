# Funding order

`routing.funding-order` ranks what pays for a request, most preferred first.

```yaml
routing:
  strategy: soonest-reset-first
  session-affinity: true
  session-affinity-rebind-on: quota
  funding-order: ["allowance", "api-credit", "usage-credit"]
```

| Class | Meaning |
| --- | --- |
| `allowance` | A subscription sign-in with plan allowance left. |
| `api-credit` | An API key, charged to that organization's credit. |
| `usage-credit` | A subscription sign-in that is past its plan allowance and still answers by drawing paid credits. |

The order applies ahead of credential `priority`. Priority then orders
credentials inside the chosen class, and the routing strategy picks among
those. Model support, cooldowns, caller eligibility and retry exclusions apply
as usual. Classes left out of the list rank last, in the order shown above. An
empty list disables ranking. An unknown or repeated class name disables it too
and logs an error.

## How a subscription becomes usage-credit

A Codex account at its plan limit does not fail. It answers from its credit
balance and reports `x-codex-limit-reached: true` with a window at 100%. No
error ever removes it from selection, so the selector reads those headers. The
account is `usage-credit` from the response that reports the limit until the
exhausted window's reset time. After that it is `allowance` again.

A Claude subscription with extra usage switched on behaves the same way. Past
its plan allowance Anthropic answers from extra usage and marks the response:
`anthropic-ratelimit-unified-status: rejected` together with
`anthropic-ratelimit-unified-overage-status: allowed` or `allowed_warning`, or
`anthropic-ratelimit-unified-overage-in-use: true`. Claude Code reads the same
headers the same way. A Claude subscription without extra usage is refused at
its limit and cools down through the normal quota handling, so it is never a
candidate while exhausted.

Claude limits come in two kinds, and the class is read per requested model:

- The `5h` and `7d` windows are shared by every model on the account. The
  newest response of any model on the account is the evidence for them. A
  shared window running out therefore reaches every model at once, and a model
  that has been steered away learns from the other models' responses when the
  window recovers.
- Any other window, such as `7d_oi` for the weekly allowance included for one
  model, belongs to the model whose response reported it. Only that model's
  own latest response counts. One model running out does not move another
  model's requests.

The account is `usage-credit` for a model until the latest reset among the
windows that apply to it and are reported as rejected. When a response marks
extra usage without a rejected window, the reset of the window named by
`representative-claim` is used, then the response's overall reset, then a hold
of 30 minutes.

Model state is kept under the model the credential is really asked for. A
client alias or a credential prefix makes that differ from the model in the
request, so the manager resolves it for each candidate before selection.

Limits of the Claude rule:

- It was written from Claude Code's handling of these headers and tested with
  constructed responses. It had not been observed against a live account on
  extra usage when it was written.
- The snapshot does not record whether the response was an answer or a
  refusal. A refusal that carries a rejected plan status with an allowed extra
  usage status reads as extra usage. Such an account is cooling down in any
  case, and its next answer corrects the reading.

The classification comes from the latest responses only. A Codex reading that
arrives without a window to say when it ends, which happens when Codex reports
a window above 100%, is trusted for 30 minutes and then checked again with one
request. A subscription with no quota headers yet counts as `allowance`. After
a restart the first request to an exhausted account therefore draws paid usage
once and corrects the view.

A quota reset through the management API (`routing/cooldown/reset`, or the
older `reset-quota`) also forgets what the account last reported, on the
account and on each model. Clients call it when a plan reset was redeemed or
usage was added outside the proxy. The account then counts as `allowance`
until its next answer.

## Bound sessions

With session affinity, a bound session keeps its account while healthy. The
funding order is the one exception. When a credential of the same provider is
available in a better class, the session moves to it on its next request. This
covers explicit session IDs, inherited child bindings and LCP matching.

A request keeps its account when it refers to state that only that account
holds:

- an explicit credential pin, including Claude Thread owner pins set by the
  manager
- Claude Thread continuation IDs, a reused container, workspace custom Skills,
  file references in image, document or container-upload blocks, and encrypted
  advisor results
- a Responses request that names `previous_response_id` or a conversation, or
  refers to an uploaded file, a container or a vector store. The next request
  that carries its full input is portable.

A downstream Codex WebSocket connection is pinned to its account for as long
as it stays open, so such a session moves when it next connects.

The selector never copies, strips or rewrites hosted resources. Moving a
session does not change its model, effort or history. It can rebuild the
upstream prompt cache once. `session-affinity-rebind-on: never` keeps every
existing binding and still applies the order to new sessions.

## Limits

This is a routing preference, not a spending cap. A lower class is used when
nothing better is available. A transient failure on a preferred credential can
send that request to a lower class under the normal retry policy.

A move assumes the conversation's history is accepted by the destination
account. That holds between two sign-ins of the same kind, which is also what
quota failover relies on. The binding changes when the destination is picked,
before it has answered. A destination that rejects the conversation keeps the
session until the binding expires.

Any sign-in that is not an API key counts as `allowance` unless it is
recognised as drawing credits. That includes service accounts on mixed routes.

The policy runs in the local session-affinity selector, so it requires
`session-affinity: true`. A Home-controlled or plugin-owned scheduling decision
must implement its own policy. Changing the order through a configuration
reload recreates the selector, like other affinity settings, and clears its
local bindings.
