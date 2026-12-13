package nex_datastore_super_mario_maker

// Hooks for the network's activity ledger (see package ledger and activity_local.go in the main package). They are nil unless
// the owner turned the ledger on, and they only observe: what the game is told never depends on them.
var (
	// OnRate is called after the game rated a level in a slot (the importer's convention: slot 2 counts clears, slot 3 attempts,
	// slot 5 stars). pid is the player who rated.
	OnRate func(pid uint32, dataID uint64, slot uint8, value int32)

	// OnCourseRecord is called after a player's clear time (milliseconds) on a level was uploaded.
	OnCourseRecord func(pid uint32, dataID uint64, score int32)
)

var (
	// OnUpload is called after a player finished uploading a level (the file is in place).
	OnUpload func(pid uint32, dataID uint64)

	// OnDelete is called after a player deleted an object in the game.
	OnDelete func(pid uint32, dataID uint64)
)
