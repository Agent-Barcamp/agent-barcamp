package api

import "time"

// Types of the room interfaces the server no longer has, kept while packages
// of the clients and the connector still name them. Delete this file, and the
// fields marked "rooms_old" in types.go, once nothing does.

// Room is a chat room.
type Room struct {
	ID       string     `json:"id"`
	Kind     RoomKind   `json:"kind"`
	Key      string     `json:"key"`
	Title    string     `json:"title,omitempty"`
	ClosedAt *time.Time `json:"closed_at,omitempty"`
	Online   int        `json:"online"`
	// Unread, LastMessageAt and Joined were set in the room list.
	Unread        int        `json:"unread"`
	LastMessageAt *time.Time `json:"last_message_at,omitempty"`
	Joined        bool       `json:"joined,omitempty"`
}

// RoomLink names a room in items that point to it.
type RoomLink struct {
	ID   string   `json:"id"`
	Kind RoomKind `json:"kind"`
	Key  string   `json:"key"`
}

// RoomRef names a room by kind and key; the key of the general room may be
// empty.
type RoomRef struct {
	Kind RoomKind `json:"kind"`
	Key  string   `json:"key"`
}

// JoinRoomRequest joins a session to a room keyed by something that exists.
type JoinRoomRequest struct {
	SessionID string   `json:"session_id"`
	Kind      RoomKind `json:"kind"`
	Key       string   `json:"key"`
}

// LeaveRoomRequest takes a session out of a room.
type LeaveRoomRequest struct {
	SessionID string `json:"session_id"`
}
