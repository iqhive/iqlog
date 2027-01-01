module github.com/iqhive/iqlog/bench

go 1.27.0

replace github.com/iqhive/iqlog => ../

replace bitbucket.org/iqhive/iqlog/v3 => ./legacyshim

require (
	bitbucket.org/iqhive/iqlog/v3 v3.0.0
	github.com/iqhive/iqlog v1.0.26
	github.com/phuslu/log v1.0.140
	github.com/rs/zerolog v1.35.1
)

require (
	github.com/mattn/go-colorable v0.1.16 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/term v0.49.0 // indirect
)
