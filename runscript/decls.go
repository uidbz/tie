package runscript

import (
	"reflect"

	risor "github.com/deepnoodle-ai/risor/go/v3"
)

// Methods derived from a Go *T result are typed T | null, which would make
// every chain fail the checker. So each method of a script handle gets an
// explicit signature (also naming the parameters for diagnostics). The
// TestEverySignatureCovered test keeps this table complete.

const (
	sigRunRec = "{name: string, path: string, size: int, isDir: bool, hash: string}[]"
)

var clientSigs = map[string]string{
	"With":           "(cfg: map<any>) => Client !",
	"Args":           "() => string[]",
	"Headless":       "() => bool",
	"Runner":         "() => string",
	"Upload":         "(path: string) => Upload !",
	"NoInput":        "() => Upload !",
	"UploadBatch":    "(paths: string[]) => Upload !",
	"UploadFullPath": "(paths: string[]) => Upload !",
	"Download":       "(hash: string, dest: string) => null !",
	"Run":            "(image: string, jobType: string, hash: string, settings: map<any>) => Run !",
	"RunCPU":         "(image: string, hash: string, settings: map<any>) => Run !",
	"RunGPU":         "(image: string, hash: string, settings: map<any>) => Run !",
	"Tree":           "(hash: string) => Tree",
	"From":           "(step: string) => Tree",
	"Merge":          "(trees: Tree[]) => Tree !",
	"Has":            "(step: string) => bool",
	"Seed":           "(step: string, hashOrPath: string) => null !",
}

var uploadSigs = map[string]string{
	"Hash":   "() => string",
	"Run":    "(image: string, jobType: string, settings: map<any>) => Run !",
	"RunCPU": "(image: string, settings: map<any>) => Run !",
	"RunGPU": "(image: string, settings: map<any>) => Run !",
}

var runSigs = map[string]string{
	"Hash":       "() => string",
	"OutputHash": "() => string",
	"InputHash":  "() => string",
	"JobID":      "() => string",
	"Status":     "() => string",
	"Log":        "() => string",
	"AppOutput":  "() => string",
	"Percent":    "() => float",
	"Download":   "(dest: string) => Run !",
	"Files":      "() => " + sigRunRec + " !",
	"Run":        "(image: string, jobType: string, settings: map<any>) => Run !",
	"RunCPU":     "(image: string, settings: map<any>) => Run !",
	"RunGPU":     "(image: string, settings: map<any>) => Run !",
	"Tree":       "() => Tree",
	"Remember":   "(step: string) => Run !",
}

var treeSigs = map[string]string{
	"From":     "(step: string) => Tree",
	"File":     "(path: string) => Tree !",
	"Files":    "(paths: string[]) => Tree !",
	"Glob":     "(pattern: string) => Tree !",
	"As":       "(name: string) => Tree !",
	"Optional": "() => Tree !",
	"Merge":    "(trees: Tree[]) => Tree !",
	"Hash":     "() => string !",
	"Download": "(dest: string) => null !",
	"Run":      "(image: string, jobType: string, settings: map<any>) => Run !",
	"RunCPU":   "(image: string, settings: map<any>) => Run !",
	"RunGPU":   "(image: string, settings: map<any>) => Run !",
}

func methodOpts(sigs map[string]string) []risor.MethodOption {
	opts := make([]risor.MethodOption, 0, len(sigs))
	for name, sig := range sigs {
		opts = append(opts, risor.ForMethod(name, risor.Signature(sig)))
	}
	return opts
}

// handleTypes lists every script handle type with its signature table.
func handleTypes() []handleType {
	return []handleType{
		{reflect.TypeOf((*Client)(nil)), clientSigs},
		{reflect.TypeOf((*Upload)(nil)), uploadSigs},
		{reflect.TypeOf((*Run)(nil)), runSigs},
		{reflect.TypeOf((*Tree)(nil)), treeSigs},
	}
}

type handleType struct {
	typ  reflect.Type
	sigs map[string]string
}

// Decls are the script declarations for brand b: every handle type and the
// client global.
func Decls(b Brand) []risor.Decl {
	return []risor.Decl{
		risor.Methods[*Client]("Client", methodOpts(clientSigs)...),
		risor.Methods[*Upload]("Upload", methodOpts(uploadSigs)...),
		risor.Methods[*Run]("Run", methodOpts(runSigs)...),
		risor.Methods[*Tree]("Tree", methodOpts(treeSigs)...),
		risor.Var(b.globalName(), "Client"),
	}
}
