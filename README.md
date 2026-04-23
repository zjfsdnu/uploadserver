# 上传服务器 (Upload Server)

一个轻量级的文件上传服务器，支持断点续传、秒传、拖拽上传和多文件并发上传。

## 功能特性

- 📤 **断点续传**：支持大文件上传中断后继续上传
- ⚡ **秒传**：基于文件哈希的快速上传
- 🖱️ **拖拽上传**：支持文件拖拽到浏览器窗口上传
- 📁 **多文件并发**：支持同时上传多个文件
- 🎨 **简洁界面**：内置响应式上传界面
- 🛠️ **可配置**：支持通过配置文件自定义服务器参数

## 技术栈

- **后端**：Go 语言
- **前端**：原生 HTML + JavaScript
- **存储**：本地文件系统

## 快速开始

### 前置条件

- Go 1.20 或更高版本

### 安装

1. 克隆仓库：
   ```bash
   git clone https://github.com/zjfsdnu/uploadserver.git
   cd uploadserver
   ```

2. 构建项目：
   ```bash
   go build -o uploadserver main.go
   ```

3. 运行服务器：
   ```bash
   ./uploadserver
   ```

   服务器默认在 `http://localhost:8081` 启动。

## 配置

服务器启动时会自动创建 `config.json` 配置文件（如果不存在），包含以下默认配置：

```json
{
  "listen_addr": ":8081",
  "upload_dir": "./uploads",
  "temp_dir": "./uploads/.tmp",
  "max_chunk_size": 4194304,
  "max_file_size": 10737418240
}
```

- `listen_addr`：服务器监听地址和端口
- `upload_dir`：上传文件存储目录
- `temp_dir`：临时文件存储目录（用于分片上传）
- `max_chunk_size`：单个分片最大大小（字节）
- `max_file_size`：单个文件最大大小（字节）

## API 文档

### 1. 检查文件是否已存在（秒传）

**请求**：
- 方法：`POST`
- 路径：`/api/check`
- 内容类型：`application/json`
- 请求体：
  ```json
  {
    "hash": "文件的 SHA-256 哈希值",
    "filename": "原始文件名"
  }
  ```

**响应**：
- 成功（文件已存在）：
  ```json
  {
    "exists": true,
    "filename": "服务器上的文件名"
  }
  ```
- 成功（文件不存在）：
  ```json
  {
    "exists": false
  }
  ```

### 2. 获取已上传分片状态（断点续传）

**请求**：
- 方法：`GET`
- 路径：`/api/status?hash=文件的 SHA-256 哈希值`

**响应**：
```json
{
  "chunks": [0, 1, 3, 5]  // 已上传的分片索引列表
}
```

### 3. 上传单个分片

**请求**：
- 方法：`POST`
- 路径：`/api/chunk`
- 内容类型：`multipart/form-data`
- 表单字段：
  - `hash`：文件的 SHA-256 哈希值
  - `index`：分片索引（从 0 开始）
  - `total`：总分片数
  - `chunk`：分片文件数据

**响应**：
```json
{
  "ok": true,
  "index": 0  // 上传的分片索引
}
```

### 4. 合并分片为最终文件

**请求**：
- 方法：`POST`
- 路径：`/api/merge`
- 内容类型：`application/json`
- 请求体：
  ```json
  {
    "hash": "文件的 SHA-256 哈希值",
    "filename": "原始文件名",
    "total": 总分片数,
    "file_size": 文件总大小（字节）
  }
  ```

**响应**：
```json
{
  "ok": true,
  "filename": "服务器上的文件名",
  "size": 文件大小
}
```

## 前端界面

服务器内置了一个简洁的上传界面，访问根路径（如 `http://localhost:8081`）即可使用。界面支持：

- 拖拽文件上传
- 点击选择文件
- 实时上传进度显示
- 上传速度和剩余时间计算
- 秒传和断点续传状态显示
- 多文件并发上传

## 部署

### 生产环境部署

1. 配置 `config.json` 文件，设置合适的端口、存储路径和大小限制
2. 构建可执行文件：
   ```bash
   go build -o uploadserver main.go
   ```
3. 使用 systemd 或其他服务管理工具配置为系统服务

### Docker 部署

```dockerfile
FROM golang:1.20-alpine AS builder
WORKDIR /app
COPY . .
RUN go build -o uploadserver main.go

FROM alpine:latest
WORKDIR /app
COPY --from=builder /app/uploadserver .
RUN mkdir -p uploads uploads/.tmp
EXPOSE 8081
CMD ["./uploadserver"]
```

## 安全性

- 服务端对文件哈希进行验证，防止恶意文件上传
- 限制单个分片和总文件大小，防止资源耗尽
- 上传的文件存储在配置的目录中，不影响系统其他部分
- 前端使用现代浏览器的 File API 和 Web Crypto API 进行文件处理

## 性能优化

- 分片上传：大文件被分割成小块上传，提高可靠性
- 并发上传：根据网络速度自动调整并发上传数
- 秒传机制：相同文件只存储一次，节省存储空间
- 断点续传：上传中断后可继续，无需重新上传

## 贡献

欢迎提交 Issue 和 Pull Request！

## 许可证

[MIT License](LICENSE)
