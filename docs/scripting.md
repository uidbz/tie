# Scripting runs

A tie script uploads inputs, runs jobs on a runner, chains their outputs and
downloads the results. Scripts are [Risor v3](https://github.com/deepnoodle-ai/risor)
programs, run by `tie-run`:

```bash
tie-run new-script myapp:latest     # writes run.tie
tie-run run.tie                     # runs it; arguments after the name go to the script
```

```
// tie run script (Risor v3).
const lab = tie;
const input = "test-input";
const output = "test-output";
const settings = {mynumber: 42};

const run = lab.upload(input).runCPU("myapp:latest", settings);
const _ = print("==> App output:\n" + run.appOutput());

run.download(output)
```

## The language in one minute

A program is a list of `const name = expression;` lines followed by **one final
expression**, which is the script's result (printed unless it is null or a
handle). There is no `let`, no assignment, no loops and no `return`.

- **Side effects** are calls. A call runs when its line is evaluated, in source
  order, so `const _ = print("hello");` prints. `_` is the name for a value you
  do not need.
- **Branching** is an expression: `if (x > 1) { "big" } else { "small" }`.
- **Lists** use methods: `names.map(n => n + ".txt")`, `.filter(...)`.
- **Records** are `{key: value}`; `{...base, extra: 1}` copies and extends.
- **Recovering from a failure**: `try { risky() } catch (e) { "fallback" }`.
- **Standard functions**: `print`, `eprint`, `now()`, `len`, `string`, `int`, ...,
  `strings.*`, `filepath.*`, `os.env/exists/readFile/listDir/cwd`, and the
  `json`, `time`, `math` and `base64` groups.

Mistakes in a script are found **before anything runs**: a misspelled method, a
wrong argument type or a missing name stops the script with the line, a caret
and a message, and nothing has been uploaded yet.

## Errors stop the script

Every step that can fail (upload, run, download, a bad selector) raises. The
script stops at the first failure and the process exits 1, with the failing line
shown. A job that fails reports the job's own error message.

`try ... catch (e)` recovers, and the script goes on, but a script that hit a
failure **still exits 1**, so a CI job cannot miss it.

## The client

The script global (`tie`) is an immutable client. `with` returns a configured
copy:

| key | meaning |
|---|---|
| `runner` | runner URL or bare host (default: `$TIE_RUNNER`) |
| `store` | filehost store to upload into |
| `debug` | request dumps and verbose job logging |
| `app` | a path or URL of an app injected into later runs; `""` returns to the built-in app |

| call | result |
|---|---|
| `args()` | the command-line arguments after the script name |
| `upload(path)`, `noInput()`, `uploadBatch(paths)`, `uploadFullPath(paths)` | an `Upload` (`.hash()`); batch flattens to base names, full-path keeps directories |
| `download(hash, dest)` | fetches a tree |
| `run(image, jobType, hash, settings)`, `runCPU(...)`, `runGPU(...)` | a `Run` |

`upload(...)`, `Run` and `Tree` all offer `run`, `runCPU` and `runGPU`, so steps
chain: `lab.upload(a).runCPU("one", {}).runCPU("two", {}).download("out")`.

A `Run` has `hash()`, `outputHash()`, `inputHash()`, `jobID()`, `status()`,
`log()`, `appOutput()` (the log without image-pull and protocol lines),
`percent()`, `files()`, `download(dest)` (returns the run), `tree()` and
`remember(step)`.

## Selecting inputs

A `Tree` selects part of existing output trees as a job's input. Nothing is
downloaded or re-uploaded; only a small manifest is written.

```
const lab = tie;
const a = lab.upload("data").runCPU("prep:latest", {});
const _ = a.remember("prep");
const input = lab.from("prep").glob("*.tsv").merge([lab.tree("0123").file("ref.fa")]);
input.runCPU("align:latest", {}).download("out")
```

`tree(hash)`, `from(step)`, `merge([trees])`, `run.tree()` start a selection;
`file(path)`, `files([paths])`, `glob(pattern)`, `as(name)`, `optional()`,
`from(step)` and `merge([...])` refine it; `hash()`, `run*` and `download(dest)`
finish it. Builders never change the tree they are called on. `has(step)` and
`seed(step, hashOrPath)` let a script skip steps it already has output for.

## Pipelines

A pipeline declares a whole step graph and hands it to the runner to sequence,
so the script can exit while it runs:

```
const lab = tie;
const p = lab.pipeline("analysis")
  .seed("raw", "data")
  .stepCPU("align", "align:latest", lab.from("raw"), {threads: 4})
  .stepCPU("report", "report:latest", lab.from("align"), {});
const run = p.run();                 // submit and wait, or p.submit() to return at once
run.download("report", "out")
```

A `PipelineRun` has `id()`, `status()`, `refresh()`, `wait()`, `failed()`,
`stepStatus(step)`, `output(step)`, `tree(step)`, `download(step, dest)`,
`resume()` and `resumeFrom(step)`. `wait()` raises when the run failed; the handle
you already hold shows which step did:

```
const lab = tie;
const p = lab.pipeline("analysis").stepCPU("align", "align:latest", lab.tree("0123"), {});
const run = p.submit();
const done = try { run.wait() } catch (e) { run };
done.stepStatus("align")
```

## Distributions

The engine is brand-free. A downstream tool names the script global, the file
extension, the default runner and its environment variables with a
`runscript.Brand` and calls `runscript.RunFile`.
