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
- An expression's `scope` is a struct that holds the expander or the folder,
  never an interface: a method called through one moves the expander to the
  heap, an allocation an `Expand`.
- A `range` is a `series` until an array is taken from it. Built where it is
  read, a fold that tries an `each` from every position of a long array
  computes the range at each of them and passes its bound.
- A fit `found` writes wrong fails no test by name: the whole result does not
  expand back, the fold runs again with every fit expanded, and the value
  comes back unfolded, or as `fold exceeds` its steps on a long array.
- The fuzz targets change a seed's bytes, which seldom leaves a document that
  still defines. A panic in the fold and two folds that fold again were found
  by building whole sets at random, macros of every form and a document that
  invokes them, and by changing a seed's parsed tree a value at a time, each
  checked as the targets check.
- An error's steps gather in a `trail`, innermost first, and `in` closes them
  into the `*Error` a caller reads. A new exported call that returns an
  expansion's or a definition's error closes it so: left open it is a `*trail`,
  which `errors.As` does not find as an `*Error`.
- A fuzz seed that does not define tests nothing: both targets return at the
  first refusal. A seed with a parameter no template names, or a macro name
  that is no identifier, is such a seed.
- On a shared machine `BenchmarkExpand` and `BenchmarkFold` vary by a third
  from run to run. Compare allocations, and take times back to back, several
  rounds each.
