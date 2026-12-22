🔶 **Bug** | Major

**Pay button text is nearly invisible.** The Pay button's inline style sets `background: "#dfe7e4"` with `color: "#ffffff"`, overriding `.btn`'s brand green. White on pale grey-green is about 1.3:1 contrast, far below the 4.5:1 WCAG AA minimum. The checkout's only call to action reads as a blank, disabled-looking bar. Soften it by lightening the brand green, not by pairing white text with a near-white fill.

**Impact if merged:** Shoppers on the checkout page can barely read the Pay button label and may take it for disabled, which hurts conversion and fails accessibility requirements.

<details><summary>Why Major?</summary>

It is the primary checkout action and is unreadable for most users on every page load, though the button still works.

</details>

```suggestion
          <button className="btn" style={{ width: "100%" }}>Pay ${total}</button>
```
