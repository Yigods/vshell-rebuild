package agent

import "time"

func timeNowPlus(sec int) time.Time { return time.Now().Add(time.Duration(sec) * time.Second) }
func timeZero() time.Time           { return time.Time{} }
func timeSecond() time.Duration     { return time.Second }
