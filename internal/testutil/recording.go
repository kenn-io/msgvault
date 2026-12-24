package testutil

import "encoding/binary"

// RecordingWAV returns a complete synthetic PCM silence fixture.
func RecordingWAV() []byte {
	data := make([]byte, 48)
	copy(data, "RIFF")
	binary.LittleEndian.PutUint32(data[4:], 40)
	copy(data[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:], 16)
	binary.LittleEndian.PutUint16(data[20:], 1)
	binary.LittleEndian.PutUint16(data[22:], 1)
	binary.LittleEndian.PutUint32(data[24:], 16000)
	binary.LittleEndian.PutUint32(data[28:], 32000)
	binary.LittleEndian.PutUint16(data[32:], 2)
	binary.LittleEndian.PutUint16(data[34:], 16)
	copy(data[36:], "data")
	binary.LittleEndian.PutUint32(data[40:], 4)
	return data
}

// EmptyRecordingWAV returns a valid PCM WAV header with no samples.
func EmptyRecordingWAV() []byte {
	data := RecordingWAV()[:44]
	binary.LittleEndian.PutUint32(data[4:], 36)
	binary.LittleEndian.PutUint32(data[40:], 0)
	return data
}
