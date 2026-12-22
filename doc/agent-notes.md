# Agent Notes

What agents working on toml learned that no rule in [AGENTS.md](../AGENTS.md)
and nothing in the [README](../README.md) states: facts that cost a session an
hour to rediscover, and how to check them. Read it before starting. When a task
teaches you one, add it in the same PR, one bullet under its topic; delete a
note that proves wrong or that a document now states, and link the document
instead.

## The macro expander

- What `expander` holds is taken to leak, so a pointer kept in it moves its
  target to the heap: a `*call` there costs an allocation an invocation, a
  `*Budget` one an `Expand`. Copy the value in and write it back after the
  walk. `BenchmarkExpand` allocates 9,676 times an expansion; a change that
  adds none keeps that figure.
- The compiler reads `Define`'s own copy of `[macros]`, which holds no
  `[]map[string]any`: a template's static value is `[]any` all the way down,
  and the fold's comparisons (`same`, `nth`, `splice`) read nothing else.
- A fuzz seed that does not define tests nothing: both targets return at the
  first refusal. A seed with a parameter no template names, or a macro name
  that is no identifier, is such a seed.
- On a shared machine `BenchmarkExpand` and `BenchmarkFold` vary by a third
  from run to run. Compare allocations, and take times back to back, several
  rounds each.
