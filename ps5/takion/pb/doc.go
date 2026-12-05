// Package pb holds the Takion protobuf messages (package tkproto) that the PS5 exchanges on the stream
// connection: BIG, BANG, STREAMINFO, HEARTBEAT, DISCONNECT and the rest.
//
// takion.proto is copied from chiaki-ng lib/protobuf/takion.proto (AGPL-3.0); takion.pb.go is generated from it
// by protoc-gen-go and committed, so a build needs no protoc.
package pb

//go:generate protoc --go_out=. --go_opt=paths=source_relative --go_opt=Mtakion.proto=github.com/devXpro/homie-ps5/ps5/takion/pb;pb takion.proto
