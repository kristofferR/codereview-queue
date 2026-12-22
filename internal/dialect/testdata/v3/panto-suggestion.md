Reviewed up to commit:65c8137b10568f42550b89c98ed6b7a2c6e80ff1


<details>
  <summary>Additional Suggestion</summary>
  <details open> <summary>Others</summary>
 - Add a brief comment in the PR or directly above the top-level permissions block stating the intent and the tracked ticket (MSDK-4510) and rule being addressed (e.g. CKV2_GHA_1). This helps future reviewers understand why the default was tightened and avoids accidental reversion.

```yml
# Default to read-only for any job; tightened per MSDK-4510 to satisfy CKV2_GHA_1.
permissions:
  contents: read
```

</details>
</details>



<sub>

[Reviewed by Panto AI](https://www.getpanto.ai?utm_source=github&utm_medium=github_comments&utm_id=github_comments)

</sub>
