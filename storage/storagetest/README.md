# storagetest

Run executes the task ownership, fencing, query and history contracts on isolated stores. RunHistory tests history-only stores.
RunControl exercises control storage on fresh stores that implement both the baseline and control ports. It covers stored run requests, configuration revisions, outcome fields and instance claims.
CEL-only regex, suffix and size operations are outside the query AST; their old cases are replaced by supported typed comparisons.
