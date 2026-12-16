/*
 * Tencent is pleased to support the open source community by making BK-CI 蓝鲸持续集成平台 available.
 *
 * Copyright (C) 2019 Tencent.  All rights reserved.
 *
 * BK-CI 蓝鲸持续集成平台 is licensed under the MIT license.
 *
 * A copy of the MIT License is included in this file.
 *
 *
 * Terms of the MIT License:
 * ---------------------------------------------------
 * Permission is hereby granted, free of charge, to any person obtaining a copy of this software and associated
 * documentation files (the "Software"), to deal in the Software without restriction, including without limitation the
 * rights to use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of the Software, and to
 * permit persons to whom the Software is furnished to do so, subject to the following conditions:
 *
 * The above copyright notice and this permission notice shall be included in all copies or substantial portions of
 * the Software.
 *
 * THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING BUT NOT
 * LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN
 * NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY,
 * WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
 * SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
 */

package events

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"time"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/session"
	amqp "github.com/rabbitmq/amqp091-go"
)

// RunBuildQueue 与状态上报分开，领取不等待上报批次，断线后只接收新快照。
func RunBuildQueue(ctx context.Context, url, exchange, key string, sessions *session.Manager) {
	for ctx.Err() == nil {
		err := runBuildQueue(ctx, url, exchange, key, sessions)
		if ctx.Err() != nil {
			return
		}
		log.Printf("[queue] reconnecting to broker: %v", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func runBuildQueue(ctx context.Context, url, exchange, key string, sessions *session.Manager) error {
	conn, err := amqp.Dial(url)
	if err != nil {
		return err
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	if err = ch.ExchangeDeclare(exchange, "direct", true, false, false, false, nil); err != nil {
		return err
	}
	q, err := ch.QueueDeclare("", false, true, true, false, amqp.Table{"x-max-length": int32(1), "x-message-ttl": int32(5000)})
	if err != nil {
		return err
	}
	if err = ch.QueueBind(q.Name, key+".snapshot", exchange, false, nil); err != nil {
		return err
	}
	if err = ch.Qos(1, 0, false); err != nil {
		return err
	}
	snapshots, err := ch.Consume(q.Name, "", false, true, false, false, nil)
	if err != nil {
		return err
	}
	// mandatory 让无匹配绑定也能被发现。连接关闭时库会关闭返回通道。
	returned := ch.NotifyReturn(make(chan amqp.Return, 1))
	go func() {
		for range returned {
			sessions.RecordClaimPublishError()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-snapshots:
			if !ok {
				return errors.New("snapshot consumer closed")
			}
			var snapshot session.QueueSnapshot
			if err := json.Unmarshal(msg.Body, &snapshot); err == nil {
				sessions.ApplySnapshot(&snapshot)
			} else {
				log.Printf("[queue] invalid snapshot: %v", err)
			}
			if err = msg.Ack(false); err != nil {
				return err
			}
		case claim := <-sessions.Claims():
			if !sessions.Pending(claim) {
				continue
			}
			body, _ := json.Marshal(claim)
			if err = ch.PublishWithContext(ctx, exchange, key+".claim", true, false, amqp.Publishing{
				ContentType: "application/json", Body: body, Expiration: "5000",
			}); err != nil {
				sessions.RecordClaimPublishError()
				return err
			}
		}
	}
}
