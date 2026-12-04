package audio_text

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
)

// ReadWav 读取标准 16-bit PCM WAV 文件，返回完整 WAV 字节（含文件头）及元数据。
// 火山引擎 SAUC 协议要求 format=wav 时发送的音频数据保留 WAV 头，
// 按段切分完整文件字节（官方 demo 的做法），不能只发裸 PCM。
// 非 WAV 文件（如 mp3）可用 ffmpeg 转成 16kHz/16bit/单声道 WAV。
func ReadWav(path string) (content []byte, channels, bits, rate int, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	if len(data) < 44 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, 0, 0, 0, fmt.Errorf("%s 不是标准 WAV 文件（可先用 ffmpeg 转换）", path)
	}

	r := bytes.NewReader(data[12:]) // 跳过 RIFF header
	hasData := false
	for r.Len() >= 8 {
		var chunkID [4]byte
		var chunkSize uint32
		if err := binary.Read(r, binary.LittleEndian, &chunkID); err != nil {
			return nil, 0, 0, 0, err
		}
		if err := binary.Read(r, binary.LittleEndian, &chunkSize); err != nil {
			return nil, 0, 0, 0, err
		}
		// ffmpeg 输出到 stdout 时无法回填正确的 chunk size，
		// 这里截断到实际剩余字节，跳过损坏的尾部即可。
		if uint64(chunkSize) > uint64(r.Len()) {
			chunkSize = uint32(r.Len())
		}
		chunk := make([]byte, chunkSize)
		if _, err := io.ReadFull(r, chunk); err != nil {
			return nil, 0, 0, 0, err
		}
		if string(chunkID[:]) == "fmt " && len(chunk) >= 16 {
			bits = int(binary.LittleEndian.Uint16(chunk[14:16]))
			channels = int(binary.LittleEndian.Uint16(chunk[2:4]))
			rate = int(binary.LittleEndian.Uint32(chunk[4:8]))
		}
		if string(chunkID[:]) == "data" && len(chunk) > 0 {
			hasData = true
		}
		// RIFF chunk 大小为奇数时需额外跳过 1 字节对齐。
		if chunkSize%2 != 0 && r.Len() > 0 {
			_, _ = r.ReadByte()
		}
	}
	if !hasData {
		return nil, 0, 0, 0, fmt.Errorf("WAV 中没有 data 块: %s", path)
	}
	// 返回完整 WAV 字节，保持 format=wav 与官方 demo 的切分方式一致。
	return data, channels, bits, rate, nil
}

// ReadPCM 读取裸 PCM 文件（无 WAV 头），按 16kHz/16bit/单声道处理，
// 并在前面拼接一个 44 字节标准 WAV 头，便于统一走 WAV 发送流程。
func ReadPCM(path string) ([]byte, int, int, int, error) {
	pcm, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	if len(pcm) == 0 {
		return nil, 0, 0, 0, fmt.Errorf("PCM 文件为空: %s", path)
	}

	const (
		channels = 1
		bits     = 16
		rate     = 16000
	)
	dataSize := uint32(len(pcm))
	header := make([]byte, 44)
	copy(header[0:4], "RIFF")
	binary.LittleEndian.PutUint32(header[4:8], 36+dataSize)
	copy(header[8:12], "WAVE")
	copy(header[12:16], "fmt ")
	binary.LittleEndian.PutUint32(header[16:20], 16) // fmt chunk size
	binary.LittleEndian.PutUint16(header[20:22], 1)  // PCM
	binary.LittleEndian.PutUint16(header[22:24], channels)
	binary.LittleEndian.PutUint32(header[24:28], rate)
	binary.LittleEndian.PutUint32(header[28:32], uint32(rate*channels*bits/8))
	binary.LittleEndian.PutUint16(header[32:34], uint16(channels*bits/8))
	binary.LittleEndian.PutUint16(header[34:36], bits)
	copy(header[36:40], "data")
	binary.LittleEndian.PutUint32(header[40:44], dataSize)

	content := make([]byte, 0, len(header)+len(pcm))
	content = append(content, header...)
	content = append(content, pcm...)
	return content, channels, bits, rate, nil
}

// ConvertToWav 用 ffmpeg 把任意音频转为 16kHz / 16bit / 单声道 WAV 文件。
// 输出到文件而不是 stdout，ffmpeg 才能回填正确的 RIFF chunk 大小。
func ConvertToWav(src, dst string) error {
	ss := []string{
		"-v",
		"error",
		"-y",
		"-i",
		src,
		"-acodec",
		"pcm_s16le",
		"-ac",
		"1",
		"-ar",
		"16000",
		"-f",
		"wav",
		dst,
	}
	cmd := exec.Command(gFfmpeg, ss...)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg 转换失败: %w", err)
	}
	return nil
}

func SplitAudio(pcm []byte, segmentSize int) [][]byte {
	if segmentSize <= 0 {
		return nil
	}
	var segments [][]byte
	for i := 0; i < len(pcm); i += segmentSize {
		end := i + segmentSize
		if end > len(pcm) {
			end = len(pcm)
		}
		segments = append(segments, pcm[i:end])
	}
	return segments
}
