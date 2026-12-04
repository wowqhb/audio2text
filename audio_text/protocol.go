package audio_text

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
)

// WebSocket 二进制帧头（火山引擎一句话识别 / SAUC 协议）：
//
//	byte 0: 高 4 位协议版本，低 4 位 header 长度单位（1 单位 = 4 字节）
//	byte 1: 高 4 位 message type，低 4 位 specific flags
//	byte 2: 高 4 位序列化方式，低 4 位压缩方式
//	byte 3: 保留位
const (
	protocolVersion = 0b0001

	msgClientFullRequest      = 0b0001
	msgClientAudioOnlyRequest = 0b0010
	msgServerFullResponse     = 0b1001
	msgServerErrorResponse    = 0b1111

	flagNoSequence       = 0b0000
	flagPositiveSequence = 0b0001 // 后面跟随正数 seq
	flagNegativeSequence = 0b0010 // 负向包，后面不跟随 seq
	flagNegWithSequence  = 0b0011 // 后面跟随负数 seq（最后一段音频）
	flagLastPackage      = 0b0010 // 服务端响应中：最后包标记
	flagWithEvent        = 0b0100

	serializationJSON = 0b0001
	compressionGzip   = 0b0001
)

type requestHeader struct {
	msgType   byte
	flags     byte
	serialize byte
	compress  byte
}

func (h requestHeader) bytes() []byte {
	return []byte{
		protocolVersion<<4 | 1, // header 长度 = 1 个 4 字节单位
		h.msgType<<4 | h.flags,
		h.serialize<<4 | h.compress,
		0x00, // reserved
	}
}

func defaultHeader() requestHeader {
	return requestHeader{
		msgType:   msgClientFullRequest,
		flags:     flagPositiveSequence,
		serialize: serializationJSON,
		compress:  compressionGzip,
	}
}

func gzipCompress(data []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, _ = w.Write(data)
	_ = w.Close()
	return buf.Bytes()
}

func gzipDecompress(data []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

type userMeta struct {
	UID string `json:"uid,omitempty"`
}

type audioMeta struct {
	Format   string `json:"format,omitempty"`
	Codec    string `json:"codec,omitempty"`
	Rate     int    `json:"rate,omitempty"`
	Bits     int    `json:"bits,omitempty"`
	Channel  int    `json:"channel,omitempty"`
	Language string `json:"language,omitempty"`
}

type requestMeta struct {
	ModelName       string `json:"model_name,omitempty"`
	EnableITN       bool   `json:"enable_itn,omitempty"`
	EnablePUNC      bool   `json:"enable_punc,omitempty"`
	EnableDDC       bool   `json:"enable_ddc,omitempty"`
	ShowUtterances  bool   `json:"show_utterances"`
	EnableNonstream bool   `json:"enable_nonstream"`
}

type asrRequestPayload struct {
	User    userMeta    `json:"user"`
	Audio   audioMeta   `json:"audio"`
	Request requestMeta `json:"request"`
}

// buildFullClientRequest: header + seq(4B) + payload size(4B) + gzip(JSON payload)
func buildFullClientRequest(seq int32, payload asrRequestPayload) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	compressed := gzipCompress(body)

	var buf bytes.Buffer
	buf.Write(defaultHeader().bytes())
	if err := binary.Write(&buf, binary.BigEndian, seq); err != nil {
		return nil, err
	}
	if err := binary.Write(&buf, binary.BigEndian, uint32(len(compressed))); err != nil {
		return nil, err
	}
	buf.Write(compressed)
	return buf.Bytes(), nil
}

// buildAudioOnlyRequest: header + seq(4B) + payload size(4B) + gzip(PCM data)
// 最后一段音频把 seq 取负数并把 flags 设为 flagNegativeSequence，表示音频发送完毕。
func buildAudioOnlyRequest(seq int32, audio []byte, last bool) ([]byte, error) {
	h := defaultHeader()
	h.msgType = msgClientAudioOnlyRequest
	if last {
		h.flags = flagNegWithSequence
		seq = -seq
	}

	compressed := gzipCompress(audio)
	var buf bytes.Buffer
	buf.Write(h.bytes())
	if err := binary.Write(&buf, binary.BigEndian, seq); err != nil {
		return nil, err
	}
	if err := binary.Write(&buf, binary.BigEndian, uint32(len(compressed))); err != nil {
		return nil, err
	}
	buf.Write(compressed)
	return buf.Bytes(), nil
}

type word struct {
	Text      string `json:"text"`
	StartTime int    `json:"start_time"`
	EndTime   int    `json:"end_time"`
}

type utterance struct {
	Text      string `json:"text"`
	StartTime int    `json:"start_time"`
	EndTime   int    `json:"end_time"`
	Definite  bool   `json:"definite"`
	Words     []word `json:"words"`
}

type responsePayload struct {
	AudioInfo struct {
		Duration int `json:"duration"`
	} `json:"audio_info"`
	Result struct {
		Text       string      `json:"text"`
		Utterances []utterance `json:"utterances"`
	} `json:"result"`
}

type asrResponse struct {
	Code          int
	Event         int
	IsLastPackage bool
	Seq           int32
	Payload       responsePayload
}

// parseResponse 解析服务端二进制帧：先按 flags 跳过 seq / last / event，
// 再按 message type 读取 payload size，最后解压并按序列化方式解析 JSON。
func parseResponse(msg []byte) (*asrResponse, error) {
	if len(msg) < 4 {
		return nil, fmt.Errorf("response too short: %d bytes", len(msg))
	}
	headerUnits := int(msg[0] & 0x0f)
	msgType := msg[1] >> 4
	flags := msg[1] & 0x0f
	serialization := msg[2] >> 4
	compression := msg[2] & 0x0f

	pos := headerUnits * 4
	if pos > len(msg) {
		return nil, fmt.Errorf("invalid header size: %d", headerUnits)
	}

	resp := &asrResponse{}
	readInt32 := func() (int32, error) {
		if pos+4 > len(msg) {
			return 0, fmt.Errorf("truncated response")
		}
		v := int32(binary.BigEndian.Uint32(msg[pos : pos+4]))
		pos += 4
		return v, nil
	}

	if flags&flagPositiveSequence != 0 || flags&flagNegativeSequence != 0 {
		seq, err := readInt32()
		if err != nil {
			return nil, err
		}
		resp.Seq = seq
	}
	if flags&flagLastPackage != 0 && msgType != msgClientAudioOnlyRequest {
		resp.IsLastPackage = true
	}
	if flags&flagWithEvent != 0 {
		event, err := readInt32()
		if err != nil {
			return nil, err
		}
		resp.Event = int(event)
	}

	switch msgType {
	case msgServerFullResponse:
		if _, err := readInt32(); err != nil { // payload size
			return nil, err
		}
	case msgServerErrorResponse:
		code, err := readInt32()
		if err != nil {
			return nil, err
		}
		resp.Code = int(code)
		if _, err := readInt32(); err != nil { // payload size
			return nil, err
		}
	}

	if pos >= len(msg) {
		return resp, nil
	}
	payload := msg[pos:]
	if compression == compressionGzip {
		var err error
		payload, err = gzipDecompress(payload)
		if err != nil {
			return nil, fmt.Errorf("decompress payload: %w", err)
		}
	}
	if serialization == serializationJSON && len(payload) > 0 {
		if err := json.Unmarshal(payload, &resp.Payload); err != nil {
			return nil, fmt.Errorf("unmarshal payload: %w", err)
		}
	}
	return resp, nil
}
