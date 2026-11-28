# horaitest

Test-only clocks, recording metrics, and storage fault hooks. Hooks must be configured before concurrent use.

FaultControlStore preserves the control port when wrapping a store. Its before-hooks can block or fail writes, and its after-hooks can observe successful and unsuccessful calls.
