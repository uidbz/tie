// Package runscript is the scripting API for runner clients. A small Risor v3
// program uploads inputs, runs jobs on a runner, chains their outputs and
// downloads the results:
//
//	const run = tie.upload("input").runCPU("image:latest", {n: 42});
//	const _ = print(run.appOutput());
//	run.download("output")
//
// Every step that can fail raises, so a script stops at the first failed step
// and the process exits 1; try { ... } catch (e) { ... } recovers.
//
// The engine is brand-free. A distribution names the script global, the file
// extension, the default runner and the environment variables through Brand,
// and calls RunFile.
package runscript
