# PDFGo [![PkgGoDev](https://pkg.go.dev/badge/github.com/xiaoqidun/pdfgo)](https://pkg.go.dev/github.com/xiaoqidun/pdfgo)
全功能、全平台、纯 Go 实现的高性能 PDF 引擎

# 实施标准
- 文档标准：ISO 32000-1（PDF 1.7）、ISO 32000-2（PDF 2.0）
- 文档格式：PDF（.pdf）
- 压缩编码：Flate、LZW、RunLength、Brotli、ASCIIHex、ASCII85
- 矢量格式：[SVG 2](https://github.com/xiaoqidun/gfxgo) 静态图形（.svg 导出）
- 图像格式：JPEG、CCITT Fax（Group 3、Group 4）、[JBIG2](https://github.com/xiaoqidun/jbig2)、[JPEG 2000](https://github.com/xiaoqidun/j2kgo)、[JPEG XL](https://github.com/xiaoqidun/jxlgo)
- 色彩空间：Gray、RGB、CMYK、CalGray、CalRGB、Lab、ICCBased、Separation、DeviceN
- 字体格式：TrueType（.ttf、.ttc）、CFF1（.otf）、Type 1、Type 3、CIDFont
- 字符映射：Adobe CMap（GB1、CNS1、Japan1、Korea1、KR、Identity）、ToUnicode
- 加密标准：Standard Security Handler（AES-256 与 AES-128 加解密、RC4 解密）

# 安装指南
```shell
go get -u github.com/xiaoqidun/pdfgo
```

# 应用案例
[OFDGo](https://github.com/xiaoqidun/ofdgo)：使用 PDFGo 将 PDF 转换为可编辑的 OFD

# 创建文档
```go
package main

import (
	"context"
	"log"
	"os"

	"github.com/xiaoqidun/pdfgo"
)

func main() {
	ctx := context.Background()
	doc := pdfgo.NewDocument(pdfgo.DocumentOptions{})
	font, err := doc.AddFontFile("font.ttf")
	if err != nil {
		log.Fatal(err)
	}
	page := doc.AddPage(pdfgo.PageA4Width, pdfgo.PageA4Height)
	page.DrawText(font, 24, 72, 750, "你好，PDFGo！")
	out, err := os.Create("test.pdf")
	if err != nil {
		log.Fatal(err)
	}
	if _, err := doc.WriteTo(ctx, out); err != nil {
		out.Close()
		log.Fatal(err)
	}
	if err := out.Close(); err != nil {
		log.Fatal(err)
	}
}
```

# 渲染全部
```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/xiaoqidun/pdfgo"
)

func main() {
	ctx := context.Background()
	reader, err := pdfgo.Open("test.pdf")
	if err != nil {
		log.Fatal(err)
	}
	defer reader.Close()
	renderer, err := pdfgo.NewRenderer(reader, pdfgo.RenderOptions{DPI: 150})
	if err != nil {
		log.Fatal(err)
	}
	defer renderer.Close()
	count, err := renderer.PageCount(ctx)
	if err != nil {
		log.Fatal(err)
	}
	for i := range count {
		out, err := os.Create(fmt.Sprintf("test_%d.png", i))
		if err != nil {
			log.Fatal(err)
		}
		if err := renderer.RenderPagePNG(ctx, i, out); err != nil {
			out.Close()
			log.Fatal(err)
		}
		if err := out.Close(); err != nil {
			log.Fatal(err)
		}
	}
}
```

# 授权协议
本项目基于 [Apache License 2.0](https://github.com/xiaoqidun/pdfgo/blob/main/LICENSE) 协议开源，版权与署名声明详见 [NOTICE](https://github.com/xiaoqidun/pdfgo/blob/main/NOTICE) 文件