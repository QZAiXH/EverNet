# EverNet 客户端第三方许可

## S4 文件加密与传输

客户端通过 `filippo.io/age` v1.4.0 加密聊天附件和私有文件。Go 模块版本和校验和见 [go.mod](go.mod) 与 [go.sum](go.sum)。下方保留该版本随附的 BSD-3-Clause 许可全文。

EverNet 使用纯 BEP 52 v2 元信息描述匿名密文对象 `blob.age`，以完整 32 字节内容标识定位密文。客户端自行实现 ENF1 认证分块协议。文件闸门验证许可和访问设备的持有证明，传输 16 KiB 块及 Merkle 证明，通过 Bitfield 和 Have 通知可用块。项目已移除 `github.com/anacrolix/torrent` 依赖。

EasyTier 覆层组件的许可、补丁及对应源码随分发包提供，详见 [EasyTier 分发说明](core/go/easytier-dist/README.md)。

## filippo.io/age v1.4.0

```text
Copyright 2019 The age Authors
Copyright 2019 Google LLC
Copyright 2022 Filippo Valsorda

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are
met:

   * Redistributions of source code must retain the above copyright
notice, this list of conditions and the following disclaimer.
   * Redistributions in binary form must reproduce the above
copyright notice, this list of conditions and the following disclaimer
in the documentation and/or other materials provided with the
distribution.
   * Neither the name of the age project nor the names of its
contributors may be used to endorse or promote products derived from
this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
"AS IS" AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
A PARTICULAR PURPOSE ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT
OWNER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL,
SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT
LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
(INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
```
