<h3>Code Review by Qodo</h3>

<code>🐞 Bugs (1)</code>  <code>📘 Rule violations (0)</code>  <code>📎 Requirement gaps (0)</code>  <code>🔗 Cross-repo conflicts (0)</code>  <code>📜 Skill insights (0)</code>

<img src="https://www.qodo.ai/wp-content/uploads/2025/11/light-grey-line.svg" height="10%" alt="Grey Divider">

<br/>

<img src="https://img.shields.io/badge/Medium-634FD1?style=flat-square" height="20px" alt="Remediation recommended">

<details>
<summary>  1.  Old gateway still serves the new listener without its rules <code>🐞 Bug</code> <code>≡ Correctness</code></summary>

<br/>

> <details open>
><summary>Description</summary>
><br/>
>
><pre>
>In <b><i>Update</i></b>, <b><i>requiredRulesIgnored</i></b> runs only after <b><i>UpdateSidecarConfiguration</i></b> has finished its
>PUT. By then an older gateway has already stored the new document, including any added listener, and
>thrown away the <b><i>required_rules</i></b> key. The apply fails and Terraform state stays on the old
>configuration, but the gateway now serves the new listener with no rules attached. That is the gap
>this attribute is supposed to close, and the error text gives no hint that the configuration change
>already reached the gateway. Unlike <b><i>Create</i></b>, which deletes the sidecar it just made, <b><i>Update</i></b> does
>nothing to undo the change.
></pre>
></details>

> <details>
><summary>Code</summary>
><br/>
>
><code>[internal/provider/sidecar_resource.go[R877-881]](https://github.com/hoophq/terraform-provider-hoop/pull/30/files#diff-16512610085f0dcd89ec79051eeb0ff8c39ea86211b22f165b60cc9d0c334436R877-R881)</code>
>
>```diff
>+	if requiredRulesIgnored(required, sc) {
>+		resp.Diagnostics.AddAttributeError(path.Root("required_rules"), "Required Rules Not Supported",
>+			requiredRulesIgnoredDetail)
>+		return
>+	}
>```
></details>

> <details>
><summary>Relevance</summary>
><br/>
>
> `●● Moderate`
>
><pre>
>No close precedent for undoing a failed write in Update. Restoring the prior document is a risky
>semantic change; related findings were split (PR #25 accepted-partially, one rejected).
></pre>
>
> [PR-#25](https://github.com/hoophq/terraform-provider-hoop/pull/25)
> [PR-#23](https://github.com/hoophq/terraform-provider-hoop/pull/23)
>
> <code>ⓘ Recommendations generated based on similar findings in past PRs</code>
></details>

> <details>
><summary>Evidence</summary>
><br/>
>
><pre>
><b><i>UpdateSidecarConfiguration</i></b> sends the new document in a PUT before <b><i>Update</i></b> checks
><b><i>requiredRulesIgnored</i></b> and returns an error. The gateway fake models an older gateway by storing
><b><i>Configuration</i></b>, ignoring <b><i>RequiredRules</i></b>, and returning success; the error branch performs no
>operation to restore the previous document. By contrast, <b><i>Create</i></b> deletes the sidecar when it
>detects the same condition (lines 752-762).
></pre>
>
> <code>[internal/provider/sidecar_resource.go\[866-881\]](https://github.com/hoophq/terraform-provider-hoop/blob/594b09904855e6459ab2f80deef91b2ee6d026a6/internal/provider/sidecar_resource.go/#L866-L881)</code>
> <code>[internal/provider/sidecar_resource.go\[752-762\]](https://github.com/hoophq/terraform-provider-hoop/blob/594b09904855e6459ab2f80deef91b2ee6d026a6/internal/provider/sidecar_resource.go/#L752-L762)</code>
> <code>[internal/provider/sidecar_resource.go\[866-880\]](https://github.com/hoophq/terraform-provider-hoop/blob/594b09904855e6459ab2f80deef91b2ee6d026a6/internal/provider/sidecar_resource.go/#L866-L880)</code>
> <code>[internal/provider/sidecar_fake_test.go\[379-416\]](https://github.com/hoophq/terraform-provider-hoop/blob/594b09904855e6459ab2f80deef91b2ee6d026a6/internal/provider/sidecar_fake_test.go/#L379-L416)</code>
> <code>[internal/provider/sidecar_resource.go\[126-134\]](https://github.com/hoophq/terraform-provider-hoop/blob/594b09904855e6459ab2f80deef91b2ee6d026a6/internal/provider/sidecar_resource.go/#L126-L134)</code>
></details>

[Dismiss ↗](https://app.qodo.ai/findings/f94a5d30-2474-4eb1-9d9d-7e6cd0ab43ef?action=dismiss&origin=git) | [View ↗](https://app.qodo.ai/findings/f94a5d30-2474-4eb1-9d9d-7e6cd0ab43ef)

<hr/>
</details>



<img src="https://www.qodo.ai/wp-content/uploads/2025/11/light-grey-line.svg" height="10%" alt="Grey Divider">

<!-- qodo-self-review-slot -->


<!-- qodo-context:start -->
<details><summary><strong>Context sources</strong></summary>

<div>&#x2705; Tickets: <a href="https://linear.app/hoophq/issue/ENG-1249/terraform-provider-sidecar-update-listeners"><code>🎫 terraform provider sidecar update listeners</code></a></div>
<details>
<summary>&#x2705; Cross-repo context — <a href="https://app.qodo.ai/management/repositories/9fd50f83-1895-4faa-ac8c-2c8de1dd1261">repo relationships</a></summary>
<div>&nbsp;&nbsp;Explored: <code>repo: <a href="https://github.com/hoophq/voight-kampff/tree/a06db866f802f167a2f3df9bb72e4f64c6d24912">hoophq/voight-kampff</a> (sha: a06db866)</code> — <a href="https://app.qodo.ai/management/relationships?repoId=9fd50f83-1895-4faa-ac8c-2c8de1dd1261&amp;relatedRepoId=eef763a0-ec9b-4d1c-8bb1-759cde3be2f5&amp;view=table">View relationship</a></div>
<div>&nbsp;&nbsp;Explored: <code>repo: <a href="https://github.com/hoophq/sidecar-loadtest/tree/35e38da0af34b525e63da26232da5038207872ed">hoophq/sidecar-loadtest</a> (sha: 35e38da0)</code> — <a href="https://app.qodo.ai/management/relationships?repoId=9fd50f83-1895-4faa-ac8c-2c8de1dd1261&amp;relatedRepoId=838133b5-1377-430c-8743-0c1c012595b7&amp;view=table">View relationship</a></div>
<div>&nbsp;&nbsp;Explored: <code>repo: <a href="https://github.com/hoophq/hoop/tree/5e4414c9789c1b1df91055d59025a6054841b553">hoophq/hoop</a> (branch: teske/eng-1249-listener-bindings, sha: 5e4414c9)</code> — <a href="https://app.qodo.ai/management/relationships?repoId=9fd50f83-1895-4faa-ac8c-2c8de1dd1261&amp;relatedRepoId=3fa59f31-0d80-40a0-af80-288f8e2e46ee&amp;view=table">View relationship</a></div>
</details>
<div>Review mode: <code>Auto: 🧠 Deep</code>: Substantial provider, client, lifecycle, validation, and compatibility logic across many edit sites.</div>
<!-- qodo-context:end -->
</details>

<img src="https://www.qodo.ai/wp-content/uploads/2025/11/light-grey-line.svg" height="10%" alt="Grey Divider">




Review updated until commit <a href="https://github.com/hoophq/terraform-provider-hoop/commit/728f536129a458a68de82b1697242b50f40afcba">728f536</a> · Dec 22, 2026 20:03 UTC <code>🧠 Deep</code>

<!-- https://github.com/hoophq/terraform-provider-hoop/commit/728f536129a458a68de82b1697242b50f40afcba -->

<a href="https://www.qodo.ai"><img src="https://www.qodo.ai/wp-content/uploads/2025/03/qodo-logo.svg" width="80" alt="Qodo Logo"></a>
