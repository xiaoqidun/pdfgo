# PDFGo [![PkgGoDev](https://pkg.go.dev/badge/github.com/xiaoqidun/pdfgo)](https://pkg.go.dev/github.com/xiaoqidun/pdfgo)
全功能、全平台、纯 Go 实现的高性能 PDF 引擎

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