// 火山引擎「一句话识别」（SAUC, bigmodel_nostream）Go 示例。
//
// 用法：
//
//	export API_KEY=你的API_KEY
//	go run . -file test.wav
//	go run . -file test.mp3 -resource_id volc.seedasr.sauc.duration
//
// 也支持老版鉴权：-app_key xxx -access_key xxx
// 鉴权通过 WebSocket 握手 HTTP 头传递，音频按 200ms 分段以二进制帧发送；
// 最后一段用负 seq 标记结束，服务端返回整句识别结果。
package main

import (
	"context"
	"log"

	"github.com/google/uuid"
	"github.com/wowqhb/audio2text/audio_text"
)

const (
	filePath = "./test1.mp3"
	// filePath = "./test2.wav"
	// filePath = "./test3.pcm"
	// filePath = "./test4.pcm"
	// filePath = "./test5.ogg"
	// filePath = "./test6.webm"
	// filePath = "./test7.mp4"
)

func main() {
	log.SetFlags(log.Lmicroseconds | log.LstdFlags)
	uuid := uuid.NewString()
	if txt, err := audio_text.Recognize(context.Background(), uuid, filePath); err != nil {
		log.Fatalf("识别失败: %v", err)
	} else {
		log.Println(txt)
	}
}
