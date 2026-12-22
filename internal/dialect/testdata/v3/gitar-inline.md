<details>
<summary>💡 <b>Quality:</b> README edited although the task file says not to</summary>

tasks/113-scan-action.md (added in this PR) says "Do not edit README.md", but this PR adds a 9-line section to README.md (the workflow snippet and the `with: repository:` note). Either the README change is out of scope and should be dropped, or the task file should be updated to allow it so the spec matches the diff.


**Drop the README hunk from this PR and keep the usage documentation for a follow-up, or delete the 'Do not edit README.md' line from the task file if the docs change is wanted.:**
````
# Option A: revert README.md to main (git checkout main -- README.md)
# Option B: in tasks/113-scan-action.md, replace
# "Do not edit README.md. Say at the end which fixture you used..."
# with
# "Update README.md only with the workflow snippet. Say at the end which fixture you used..."
````



<sub><!-- gitar:footer-start -->Was this helpful? React with 👍 / 👎<!-- gitar:footer-end --></sub>

</details>
