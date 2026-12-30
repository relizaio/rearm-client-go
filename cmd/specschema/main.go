// Command specschema writes the JSON Schema of a CATALOG spec file from the programmatic SDL copy
// (task FDAW-504). go generate runs it from catalog/schema:
//
//	go run ../../cmd/specschema -schema ../../schema/programmatic.graphqls -out catalog.v1.schema.json
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/relizaio/rearm-client-go/catalog/schema"
)

func main() {
	sdl := flag.String("schema", "schema/programmatic.graphqls", "the programmatic SDL copy to read")
	out := flag.String("out", "catalog/schema/catalog.v1.schema.json", "the schema file to write")
	flag.Parse()
	if err := schema.GenerateFile(*sdl, *out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
