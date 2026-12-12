// Package schemas embeds the generated JSON Schemas, so caractl explain can
// read them without a server or a checkout. `make schemas` writes the files;
// this package only carries them.
package schemas

import "embed"

// FS holds the generated resource schemas.
//
//go:embed *.json
var FS embed.FS
