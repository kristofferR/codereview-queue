✅ **Fixed in `92048ed`** — average now raises ValueError on empty list instead of ZeroDivisionError, preventing the crash.

---

🟡 **Bug** | Minor

**average raises ZeroDivisionError on empty basket.** average() divides total(prices) by len(prices) with no guard, so an empty basket raises ZeroDivisionError. A new basket with no items hits this, and total([]) returns 0 without error. Return 0.0 for an empty list or raise a clear ValueError.

**Impact if merged:** Any page or API that shows the average for an empty basket crashes with an unhandled exception.

<details><summary>Why Minor?</summary>

Nothing calls `average` yet. This becomes major when something does.

</details>
