package audio_text

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gogf/gf/frame/g"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

var (
	gWsURL          = g.Cfg().GetString("doubao.sauc.ws_url")
	gResourceID     = g.Cfg().GetString("doubao.sauc.resource_id")
	gApiKey         = g.Cfg().GetString("doubao.sauc.api_key")
	gSegDuration    = g.Cfg().GetInt("doubao.sauc.seg_duration")     // 每段音频毫秒数
	gLanguage       = g.Cfg().GetString("doubao.sauc.language")      // 识别语言，可留空自动识别
	gShowUtterances = g.Cfg().GetBool("doubao.sauc.show_utterances") // 是否输出分句与词级时间戳
	gFfmpeg         = g.Cfg().GetString("doubao.sauc.ffmpeg")
)

// authHeader 构造鉴权请求头：新版用 X-Api-Key，老版用 App-Key + Access-Key。
func authHeader(resourceID string) (httpHeader map[string]string, err error) {
	header := map[string]string{
		"X-Api-Resource-Id": resourceID,
		"X-Api-Request-Id":  uuid.NewString(),
	}
	switch {
	case gApiKey != "":
		header["X-Api-Key"] = gApiKey
	default:
		return nil, fmt.Errorf("请设置 API_KEY 环境变量或 -api_key 参数（或使用 -app_key 和 -access_key）")
	}
	return header, nil
}

func Recognize(ctx context.Context, uuid, filePath string) (string, error) {
	if filePath == "" {
		return "", fmt.Errorf("请通过 -file 指定音频文件")
	}

	h, err := authHeader(gResourceID)
	if err != nil {
		return "", err
	}

	// 读取音频：
	//   - .wav：发送完整 WAV 字节（含文件头），与官方 demo 一致
	//   - .pcm：裸 PCM，补一个标准 WAV 头后发送，format 声明为 pcm
	//   - 其他：用 ffmpeg 转成 16kHz/16bit/单声道 WAV
	ext := strings.ToLower(filepath.Ext(filePath))
	audioFormat := "wav"
	var content []byte
	var channels, bits, rate int
	switch ext {
	case ".pcm", ".raw":
		audioFormat = "pcm"
		content, channels, bits, rate, err = ReadPCM(filePath)
	default:
		content, channels, bits, rate, err = ReadWav(filePath)
	}

	if err != nil && ext != ".pcm" && ext != ".raw" {
		tmp := filePath + ".converted.wav"
		if convErr := ConvertToWav(filePath, tmp); convErr != nil {
			return "", fmt.Errorf("读取音频失败: %v; 转换失败: %w", err, convErr)
		}
		defer os.Remove(tmp)
		content, channels, bits, rate, err = ReadWav(tmp)
	}
	if err != nil {
		return "", err
	}
	if channels != 1 || bits != 16 {
		log.Printf("警告: 当前音频 %d 声道 / %d bit，建议 16kHz 16bit 单声道", channels, bits)
	}

	payload := asrRequestPayload{
		User: userMeta{UID: uuid},
		Audio: audioMeta{
			Format:   audioFormat,
			Codec:    "raw",
			Rate:     rate,
			Bits:     bits,
			Channel:  channels,
			Language: gLanguage,
		},
		Request: requestMeta{
			ModelName:       "bigmodel",
			EnableITN:       true,
			EnablePUNC:      true,
			EnableDDC:       true,
			ShowUtterances:  gShowUtterances,
			EnableNonstream: false,
		},
	}

	header := make(map[string][]string, len(h))
	for k, v := range h {
		header[k] = []string{v}
	}
	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, gWsURL, header)
	if err != nil {
		return "", fmt.Errorf("连接 WebSocket 失败: %w", err)
	}
	defer conn.Close()
	log.Printf("已连接 %s (logid: %s)", gWsURL, resp.Header.Get("X-Tt-Logid"))

	// 1. 发送 full client request（JSON 配置），读取握手响应。
	seq := int32(1)
	fullReq, err := buildFullClientRequest(seq, payload)
	if err != nil {
		return "", err
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, fullReq); err != nil {
		return "", fmt.Errorf("发送配置请求失败: %w", err)
	}
	if _, data, err := conn.ReadMessage(); err != nil {
		return "", fmt.Errorf("读取握手响应失败: %w", err)
	} else if first, err := parseResponse(data); err != nil {
		log.Printf("解析握手响应失败: %v", err)
	} else if first.Code != 0 {
		return "", fmt.Errorf("服务端拒绝请求: code=%d", first.Code)
	}
	seq++

	// 2. 按实时速率分段发送音频二进制帧。
	segmentSize := channels * bits / 8 * rate * gSegDuration / 1000
	segments := SplitAudio(content, segmentSize)
	if len(segments) == 0 {
		return "", fmt.Errorf("音频数据为空")
	}

	sendErr := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(time.Duration(gSegDuration) * time.Millisecond)
		defer ticker.Stop()
		for i, segment := range segments {
			select {
			case <-ctx.Done():
				sendErr <- ctx.Err()
				return
			case <-ticker.C:
				frame, err := buildAudioOnlyRequest(seq, segment, i == len(segments)-1)
				if err != nil {
					sendErr <- err
					return
				}
				if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
					sendErr <- err
					return
				}
				seq++
			}
		}
		sendErr <- nil
	}()

	// 3. 接收识别结果，直到收到 final 包（last package）。
	var transcript string
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			select {
			case e := <-sendErr:
				return "", fmt.Errorf("发送音频失败: %w", e)
			default:
			}
			return "", fmt.Errorf("接收响应失败: %w", err)
		}
		resp, err := parseResponse(data)
		if err != nil {
			return "", err
		}
		if resp.Code != 0 {
			return "", fmt.Errorf("识别失败: code=%d", resp.Code)
		}
		result := resp.Payload.Result
		if result.Text != "" {
			transcript = result.Text
			log.Printf("识别结果(seq=%d): %s", resp.Seq, result.Text)
		}
		if gShowUtterances {
			for _, u := range result.Utterances {
				log.Printf("  分句 [%d-%dms]: %s", u.StartTime, u.EndTime, u.Text)
				for _, w := range u.Words {
					log.Printf("    词 [%d-%dms]: %s", w.StartTime, w.EndTime, w.Text)
				}
			}
		}
		if resp.IsLastPackage {
			break
		}
	}

	if err := <-sendErr; err != nil {
		return "", err
	}
	return transcript, nil
}
