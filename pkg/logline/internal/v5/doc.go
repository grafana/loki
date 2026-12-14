// Package v5 is the in-development Logline index.
//
// It forks the v3 on-disk format and the v4 packed-term extractor, adding case
// folding for the four non-ASCII runes that map to ASCII letters (U+0130,
// U+0131, U+017F, U+212A). This package will change. Do not set
// -logline-index.version=v5.
package v5
