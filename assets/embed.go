// Package assets holds static resources embedded into the folder-radio binary.
package assets

import _ "embed"

// DejaVuSansTTF is the embedded DejaVu Sans font (see fonts/LICENSE-DejaVu.txt
// and fonts/AUTHORS-DejaVu.txt for copyright and licensing information).
//
//go:embed fonts/DejaVuSans.ttf
var DejaVuSansTTF []byte
