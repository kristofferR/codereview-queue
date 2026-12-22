<!-- coderabbit-ai-generated:v1 -->

**<picture><img src="https://storage.googleapis.com/coderabbit_public_assets/review-comment-icons-v1/amber-16.svg" width="16" height="16" align="absmiddle" alt=""></picture> Minor** · **Functional Correctness** · **Quick win**

**Preserve an Off report received during the On write.**

If an Off notification arrives while this send is awaiting, the notification stores `UNDER_BED_LIGHTS_ON(False)`, but `sent_state` overwrites it with True when the write completes. The light entity then shows On and both selectors remain enabled until another report arrives.

Although this ordering is acknowledged in the PR, it leaves the shared gate inconsistent with the received report. Preserve reports received during the write rather than unconditionally replacing them with the optimistic command state.

<!-- fingerprinting:phantom:triton:mongoose55 -->

<!-- cr-indicator-types:potential_issue -->

<!-- cr-comment:v1:b5878b7347a8a0cde0504d87 -->

<!-- This is an auto-generated comment by CodeRabbit -->
