package calls

import callrules "github.com/znasllc-io/memql/component/calls"

func privateRoomCodeInfo(room *privateRoomRow, seats []seatRow) *callrules.PrivateRoomCodeInfo {
	info := &callrules.PrivateRoomCodeInfo{LastFour: room.State.CodeHint, ExpiresAt: room.State.CodeExpiresAt, GuestLimit: room.State.GuestLimit, Generation: room.State.CodeGeneration}
	for _, seat := range seats {
		if seat.PrivateCodeGeneration == room.State.CodeGeneration && seat.occupying() {
			info.Guests++
		}
	}
	return info
}
