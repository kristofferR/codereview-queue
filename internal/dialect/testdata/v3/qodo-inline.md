<img src="https://img.shields.io/badge/Medium-634FD1?style=flat-square" height="20px" alt="Remediation recommended">

1\. Old gateway still serves the new listener without its rules <code>🐞 Bug</code> <code>≡ Correctness</code>

<pre>
In <b><i>Update</i></b>, <b><i>requiredRulesIgnored</i></b> runs only after <b><i>UpdateSidecarConfiguration</i></b> has finished its
PUT. By then an older gateway has already stored the new document, including any added listener, and
thrown away the <b><i>required_rules</i></b> key. The apply fails and Terraform state stays on the old
configuration, but the gateway now serves the new listener with no rules attached. That is the gap
this attribute is supposed to close, and the error text gives no hint that the configuration change
already reached the gateway. Unlike <b><i>Create</i></b>, which deletes the sidecar it just made, <b><i>Update</i></b> does
nothing to undo the change.
</pre>


<details>
<summary><strong>Agent Prompt</strong></summary>

```
## Issue description
On Update, an older gateway can accept and store a new sidecar configuration while ignoring `required_rules`. The provider detects this only after the PUT, so an apply that adds a listener fails while the gateway retains the new listener without its rules and Terraform retains the old state.

## Fix Focus Areas
- internal/provider/sidecar_resource.go[866-881]
- internal/provider/sidecar_fake_test.go[385-416]

## Recommended Fix
Reliably determine whether the gateway supports `required_rules` before sending a configuration update that depends on it, and reject unsupported updates before changing listeners. If support cannot be established ahead of time, restore the previous configuration after detecting that the field was ignored, using the state's configuration with `documentForWrite(state.Configuration, ...)`. Add a regression test that updates an existing sidecar with a new listener against the ignoring-gateway fake and verifies that the original configuration remains unchanged. If an error can still occur after the new configuration has been stored, make its detail say that the listeners may already be served without their required rules.
```

<code>ⓘ Copy this prompt and use it to remediate the issue with your preferred AI generation tools</code>
</details>

[Dismiss ↗](https://app.qodo.ai/findings/f94a5d30-2474-4eb1-9d9d-7e6cd0ab43ef?action=dismiss&origin=git) | [View ↗](https://app.qodo.ai/findings/f94a5d30-2474-4eb1-9d9d-7e6cd0ab43ef)
