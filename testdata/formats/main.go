// Command formats gives every function that takes a format a wrong argument,
// for TestVetChecksFormats. It is not meant to run.
package main

import (
	"context"

	"github.com/iqhive/iqlog"
)

func main() {
	ctx := context.Background()
	l := iqlog.Default()

	l.InfoEvent().Msgf("%d", "text")
	l.Tracef("%d", "text")
	l.Debugf("%d", "text")
	l.Infof("%d", "text")
	l.Warnf("%d", "text")
	l.Warningf("%d", "text")
	l.Errorf("%d", "text")
	l.Printf("%d", "text")
	l.Logf(iqlog.LevelInfo, "%d", "text")
	l.LogContextf(ctx, iqlog.LevelInfo, "%d", "text")
	l.LogFWithFields(ctx, iqlog.LevelInfo, nil, "%d", "text")
	l.Panicf("%d", "text")
	l.Fatalf("%d", "text")

	iqlog.Tracef("%d", "text")
	iqlog.Debugf("%d", "text")
	iqlog.Infof("%d", "text")
	iqlog.Warnf("%d", "text")
	iqlog.Warningf("%d", "text")
	iqlog.Errorf("%d", "text")
	iqlog.Printf("%d", "text")
	iqlog.Logf(iqlog.LevelInfo, "%d", "text")
	iqlog.LogContextf(ctx, iqlog.LevelInfo, "%d", "text")
	iqlog.Panicf("%d", "text")
	iqlog.Fatalf("%d", "text")
}
