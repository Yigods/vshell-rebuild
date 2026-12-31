package runner

import _ "embed"

// Windows 插件 RunPlugin 使用的 Donut 加载器尾部代码（从原版抓包样本中提取的固定模板）。
// 许可与来源说明见 THIRD_PARTY_NOTICES.md。
//
//go:embed plugin_loader_amd64.bin
var pluginLoaderAMD64 []byte

//go:embed plugin_loader_386.bin
var pluginLoader386 []byte
