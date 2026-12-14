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

package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TencentBlueKing/bk-ci/agentprotocol/tunnelv1"
)

// CapabilityMeta 定义端侧单个能力的完整自描述元信息（对应 RFC §6.3）。
// 调用方（后台诊断接口或未来 AI Bridge）可依据 InputSchema / OutputSchema 自动生成工具定义。
type CapabilityMeta struct {
	Name         string
	Version      string
	Description  string
	InputSchema  []byte
	OutputSchema []byte
	ReadOnly     bool
	Platforms    []string
	MaxTimeout   time.Duration
	MaxConc      int
	OutputBudget int
}

// Request 封装单次能力调用的输入参数与追踪上下文。
type Request struct {
	RequestID string
	TraceID   string
	Method    string
	Caller    string
	Operator  string
	Params    []byte
}

// Result 封装单次能力调用的返回负载及是否因超出输出预算被截断。
type Result struct {
	Data        []byte
	IsJSON      bool
	IsTruncated bool
}

// StreamWriter 供支持流式分片输出的能力按序写出 STREAM_DATA 帧。
type StreamWriter interface {
	WriteChunk(data []byte) error
}

// Handler 为端侧统一能力执行接口，内置诊断工具、CI 适配层与未来进程外插件代理均实现该接口。
type Handler interface {
	Meta() CapabilityMeta
	Handle(ctx context.Context, req Request, stream StreamWriter) (Result, error)
}

// FuncHandler 方便将普通闭包包装为满足 Handler 接口的轻量适配器。
type FuncHandler struct {
	meta CapabilityMeta
	fn   func(ctx context.Context, req Request, stream StreamWriter) (Result, error)
}

// NewFuncHandler 创建基于函数的能力处理器。
func NewFuncHandler(
	meta CapabilityMeta,
	fn func(ctx context.Context, req Request, stream StreamWriter) (Result, error),
) *FuncHandler {
	return &FuncHandler{meta: meta, fn: fn}
}

// Meta 返回能力元信息。
func (h *FuncHandler) Meta() CapabilityMeta {
	return h.meta
}

// Handle 执行具体能力逻辑。
func (h *FuncHandler) Handle(ctx context.Context, req Request, stream StreamWriter) (Result, error) {
	return h.fn(ctx, req, stream)
}

type registeredCap struct {
	handler    Handler
	schemaHash string
	sem        chan struct{}
}

// Registry 维护当前宿主机支持的所有能力注册表，并在注册阶段按当前 OS 平台自动过滤不支持的能力。
// 并发规则：mu 保护 handlers 字典与整体 registryHash 的读写，支持后续 M3 动态增删外置插件能力。
type Registry struct {
	mu           sync.RWMutex
	currentOS    string
	handlers     map[string]*registeredCap
	registryHash string
}

// NewRegistry 创建针对指定操作系统（如 runtime.GOOS）的能力注册表。
func NewRegistry(currentOS string) *Registry {
	return &Registry{
		currentOS: strings.ToLower(currentOS),
		handlers:  make(map[string]*registeredCap),
	}
}

// Register 注册一个能力处理器；若该能力显式声明了 Platforms 且不包含当前系统，则静默跳过不予注册。
func (r *Registry) Register(h Handler) bool {
	if h == nil {
		return false
	}
	meta := h.Meta()
	if meta.Name == "" || !platformAllowed(r.currentOS, meta.Platforms) {
		return false
	}
	maxConc := meta.MaxConc
	if maxConc <= 0 {
		maxConc = 4
	}
	entry := &registeredCap{
		handler:    h,
		schemaHash: computeCapHash(meta),
		sem:        make(chan struct{}, maxConc),
	}

	r.mu.Lock()
	r.handlers[meta.Name] = entry
	r.recomputeRegistryHashLocked()
	r.mu.Unlock()
	return true
}

func (r *Registry) lookup(name string) (*registeredCap, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.handlers[name]
	return c, ok
}

// RefsAndHash 生成建连首帧 sys.register 所需的轻量能力摘要列表与集合整体哈希（对外隐藏内部 sys.* 方法）。
func (r *Registry) RefsAndHash() ([]*tunnelv1.CapabilityRef, string) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	names := make([]string, 0, len(r.handlers))
	for name := range r.handlers {
		if strings.HasPrefix(name, tunnelv1.PrefixSys) {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	refs := make([]*tunnelv1.CapabilityRef, 0, len(names))
	for _, name := range names {
		c := r.handlers[name]
		meta := c.handler.Meta()
		refs = append(refs, &tunnelv1.CapabilityRef{
			Name:       meta.Name,
			Version:    meta.Version,
			SchemaHash: c.schemaHash,
		})
	}
	return refs, r.registryHash
}

// Describe 返回指定名称（为空时返回全部非 sys.* 能力）的完整 JSON Schema 自描述信息。
func (r *Registry) Describe(filterNames []string) tunnelv1.DescribeCapabilitiesResp {
	r.mu.RLock()
	defer r.mu.RUnlock()

	filter := make(map[string]struct{}, len(filterNames))
	for _, n := range filterNames {
		filter[n] = struct{}{}
	}

	names := make([]string, 0, len(r.handlers))
	for name := range r.handlers {
		if strings.HasPrefix(name, tunnelv1.PrefixSys) {
			continue
		}
		if len(filter) > 0 {
			if _, ok := filter[name]; !ok {
				continue
			}
		}
		names = append(names, name)
	}
	sort.Strings(names)

	list := make([]tunnelv1.CapabilityDescriptor, 0, len(names))
	for _, name := range names {
		c := r.handlers[name]
		meta := c.handler.Meta()
		inSchema := meta.InputSchema
		if len(inSchema) == 0 {
			inSchema = []byte(`{"type":"object"}`)
		}
		outSchema := meta.OutputSchema
		if len(outSchema) == 0 {
			outSchema = []byte(`{"type":"object"}`)
		}
		list = append(list, tunnelv1.CapabilityDescriptor{
			Name:         meta.Name,
			Version:      meta.Version,
			SchemaHash:   c.schemaHash,
			Description:  meta.Description,
			InputSchema:  json.RawMessage(inSchema),
			OutputSchema: json.RawMessage(outSchema),
			ReadOnly:     meta.ReadOnly,
			Platforms:    meta.Platforms,
			MaxTimeoutMs: meta.MaxTimeout.Milliseconds(),
			MaxConc:      cap(c.sem),
			OutputBudget: meta.OutputBudget,
		})
	}
	return tunnelv1.DescribeCapabilitiesResp{
		RegistryHash: r.registryHash,
		Capabilities: list,
	}
}

// ReadOnlyCapabilities 返回全部 ReadOnly=true 的能力描述，供本地 127.0.0.1 MCP 前端动态挂载。
func (r *Registry) ReadOnlyCapabilities() []tunnelv1.CapabilityDescriptor {
	all := r.Describe(nil)
	out := make([]tunnelv1.CapabilityDescriptor, 0, len(all.Capabilities))
	for _, d := range all.Capabilities {
		if d.ReadOnly {
			out = append(out, d)
		}
	}
	return out
}

func (r *Registry) recomputeRegistryHashLocked() {
	names := make([]string, 0, len(r.handlers))
	for name := range r.handlers {
		if !strings.HasPrefix(name, tunnelv1.PrefixSys) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		c := r.handlers[name]
		_, _ = h.Write([]byte(name + "@" + c.handler.Meta().Version + ":" + c.schemaHash + ";"))
	}
	r.registryHash = hex.EncodeToString(h.Sum(nil))[:16]
}

func computeCapHash(meta CapabilityMeta) string {
	h := sha256.New()
	_, _ = h.Write([]byte(meta.Name + "|" + meta.Version + "|" + meta.Description + "|"))
	_, _ = h.Write(meta.InputSchema)
	_, _ = h.Write(meta.OutputSchema)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func platformAllowed(currentOS string, platforms []string) bool {
	if len(platforms) == 0 {
		return true
	}
	for _, p := range platforms {
		if strings.EqualFold(p, currentOS) {
			return true
		}
	}
	return false
}
