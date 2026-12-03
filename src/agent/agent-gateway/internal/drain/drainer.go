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

package drain

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bk-ci/agentgateway/internal/session"
)

// Drainer 负责网关发版退出时的 Consul 反注册与分批 GOAWAY 优雅摘流（对应 RFC §5.4）。
type Drainer struct {
	sessions   *session.Manager
	consulAddr string
	serviceID  string
	draining   atomic.Bool
}

// NewDrainer 创建摘流控制器。
func NewDrainer(sessions *session.Manager, consulAddr, serviceID string) *Drainer {
	return &Drainer{
		sessions:   sessions,
		consulAddr: strings.TrimRight(consulAddr, "/"),
		serviceID:  serviceID,
	}
}

// IsDraining 返回当前副本是否已进入拒绝新建连的摘流状态。
func (d *Drainer) IsDraining() bool {
	return d.draining.Load()
}

// RegisterConsul 在网关启动就绪后将本副本注册到 Consul（对齐 BK-CI OpenResty <tag>.<service>-<tag>.service.<domain> SRV 发现约定）。
func (d *Drainer) RegisterConsul(ctx context.Context, serviceName, tag, host string, port int) error {
	if d.consulAddr == "" {
		return nil
	}
	regName := serviceName
	tagsJSON := "[]"
	if tag != "" {
		suffix := "-" + tag
		if !strings.HasSuffix(regName, suffix) {
			regName += suffix
		}
		tagsJSON = fmt.Sprintf(`[%q]`, tag)
	}
	payload := fmt.Sprintf(
		`{"ID":%q,"Name":%q,"Tags":%s,"Address":%q,"Port":%d,`+
			`"Check":{"HTTP":"http://%s:%d/healthz","Interval":"5s","Timeout":"2s"}}`,
		d.serviceID, regName, tagsJSON, host, port, host, port,
	)
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPut,
		d.consulAddr+"/v1/agent/service/register",
		strings.NewReader(payload),
	)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("consul register status %d", resp.StatusCode)
	}
	return nil
}

// DeregisterConsul 从 Consul 反注册本副本，停止接收 OpenResty 转发的新连接。
func (d *Drainer) DeregisterConsul(ctx context.Context) {
	if d.consulAddr == "" || d.serviceID == "" {
		return
	}
	url := fmt.Sprintf("%s/v1/agent/service/deregister/%s", d.consulAddr, d.serviceID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, nil)
	if err != nil {
		return
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
}

// Execute 执行优雅摘流：标记 draining → Consul 反注册 → 在 window 内分 10 批向存量连接发送 GOAWAY → 等待连接排空。
func (d *Drainer) Execute(ctx context.Context, window time.Duration) int {
	d.draining.Store(true)
	d.DeregisterConsul(ctx)

	if window <= 0 {
		window = 60 * time.Second
	}
	all := d.sessions.Snapshot()
	if len(all) == 0 {
		return 0
	}

	batches := 10
	if len(all) < batches {
		batches = len(all)
	}
	batchInterval := window / time.Duration(batches)
	perBatch := (len(all) + batches - 1) / batches

	sent := 0
	for i := 0; i < len(all); i += perBatch {
		end := i + perBatch
		if end > len(all) {
			end = len(all)
		}
		for _, sess := range all[i:end] {
			_ = sess.SendGoAway("gateway_draining", 500, 5000)
			sent++
		}
		if end < len(all) {
			select {
			case <-ctx.Done():
				return sent
			case <-time.After(batchInterval):
			}
		}
	}

	// 等待存量连接主动迁移完毕或上下文超时后强制关闭剩余连接
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for d.sessions.Count() > 0 {
		select {
		case <-ctx.Done():
			for _, rem := range d.sessions.Snapshot() {
				rem.Close("drain timeout force close")
			}
			return sent
		case <-ticker.C:
		}
	}
	return sent
}
