//go:build !capdump

package core

func capRead(s *session, pt []byte) {}

func capSend(s *session, pt []byte) {}
