module github.com/iqhive/iqlog/examples/hero

go 1.27.0

require (
	github.com/iqhive/banner v1.0.6
	github.com/iqhive/iqlog v0.0.0-00010101000000-000000000000
)

require (
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/term v0.49.0 // indirect
)

replace github.com/iqhive/iqlog => ../..
