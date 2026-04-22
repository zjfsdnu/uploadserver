package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// ---- Config ---------------------------------------------------------------

type Config struct {
	ListenAddr   string `json:"listen_addr"`
	UploadDir    string `json:"upload_dir"`
	TempDir      string `json:"temp_dir"`
	MaxChunkSize int64  `json:"max_chunk_size"` // bytes, per-chunk request limit
	MaxFileSize  int64  `json:"max_file_size"`  // bytes, total file size limit
}

var cfg Config

func defaultConfig() Config {
	return Config{
		ListenAddr:   ":8081",
		UploadDir:    "./uploads",
		TempDir:      "./uploads/.tmp",
		MaxChunkSize: 4 * 1024 * 1024,         // 4 MB
		MaxFileSize:  10 * 1024 * 1024 * 1024, // 10 GB
	}
}

func loadConfig(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		cfg = defaultConfig()
		return saveConfig(path)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewDecoder(f).Decode(&cfg)
}

func saveConfig(path string) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// ---- File index (秒传) ----------------------------------------------------

type fileIndex struct {
	mu   sync.RWMutex
	data map[string]string // SHA-256 hex -> saved filename
	path string
}

func newFileIndex(path string) *fileIndex {
	fi := &fileIndex{path: path, data: map[string]string{}}
	_ = fi.load()
	return fi
}

func (fi *fileIndex) load() error {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	b, err := os.ReadFile(fi.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, &fi.data)
}

func (fi *fileIndex) get(hash string) (string, bool) {
	fi.mu.RLock()
	defer fi.mu.RUnlock()
	v, ok := fi.data[hash]
	return v, ok
}

func (fi *fileIndex) set(hash, name string) error {
	fi.mu.Lock()
	defer fi.mu.Unlock()
	fi.data[hash] = name
	b, err := json.MarshalIndent(fi.data, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(fi.path, b, 0o644)
}

// ---- Merge lock (per hash) ------------------------------------------------

var mergeMus sync.Map // hash -> *sync.Mutex

func getMergeMu(hash string) *sync.Mutex {
	v, _ := mergeMus.LoadOrStore(hash, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// ---- Global state ---------------------------------------------------------

var idx *fileIndex

// ---- Helpers --------------------------------------------------------------

func jsonOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("json encode", "err", err)
	}
}

func jsonErr(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// safeHash validates a lowercase hex SHA-256 string (64 chars) to block path traversal.
func safeHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	for _, c := range h {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// uploadedChunks reads the temp dir and returns sorted received chunk indices.
func uploadedChunks(hash string) []int {
	dir := filepath.Join(cfg.TempDir, hash)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []int{}
	}
	var chunks []int
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "chunk_") {
			n, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "chunk_"))
			if err == nil {
				chunks = append(chunks, n)
			}
		}
	}
	slices.Sort(chunks)
	return chunks
}

// ---- Handlers -------------------------------------------------------------

// POST /api/check — 秒传：检查文件是否已存在
func handleCheck(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Hash     string `json:"hash"`
		Filename string `json:"filename"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, "invalid request", http.StatusBadRequest)
		return
	}
	if !safeHash(req.Hash) {
		jsonErr(w, "invalid hash", http.StatusBadRequest)
		return
	}
	if name, ok := idx.get(req.Hash); ok {
		if _, err := os.Stat(filepath.Join(cfg.UploadDir, name)); err == nil {
			jsonOK(w, map[string]any{"exists": true, "filename": name})
			return
		}
	}
	jsonOK(w, map[string]any{"exists": false})
}

// GET /api/status?hash=xxx — 返回已接收的分片索引列表（断点续传）
func handleStatus(w http.ResponseWriter, r *http.Request) {
	hash := r.URL.Query().Get("hash")
	if !safeHash(hash) {
		jsonErr(w, "invalid hash", http.StatusBadRequest)
		return
	}
	jsonOK(w, map[string]any{"chunks": uploadedChunks(hash)})
}

// POST /api/chunk — 上传单个分片（multipart/form-data）
func handleChunk(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, cfg.MaxChunkSize+4096)
	if err := r.ParseMultipartForm(cfg.MaxChunkSize + 4096); err != nil {
		jsonErr(w, "chunk too large", http.StatusRequestEntityTooLarge)
		return
	}

	hash := r.FormValue("hash")
	if !safeHash(hash) {
		jsonErr(w, "invalid hash", http.StatusBadRequest)
		return
	}

	chunkIndex, err := strconv.Atoi(r.FormValue("index"))
	if err != nil || chunkIndex < 0 {
		jsonErr(w, "invalid index", http.StatusBadRequest)
		return
	}
	total, err := strconv.Atoi(r.FormValue("total"))
	if err != nil || total <= 0 || total > 100000 {
		jsonErr(w, "invalid total", http.StatusBadRequest)
		return
	}
	if chunkIndex >= total {
		jsonErr(w, "index out of range", http.StatusBadRequest)
		return
	}

	f, _, err := r.FormFile("chunk")
	if err != nil {
		jsonErr(w, "missing chunk data", http.StatusBadRequest)
		return
	}
	defer f.Close()

	chunkDir := filepath.Join(cfg.TempDir, hash)
	if err := os.MkdirAll(chunkDir, 0o755); err != nil {
		slog.Error("mkdir chunk dir", "err", err)
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}

	dst, err := os.Create(filepath.Join(chunkDir, fmt.Sprintf("chunk_%d", chunkIndex)))
	if err != nil {
		slog.Error("create chunk file", "err", err)
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	defer dst.Close()

	if _, err := io.Copy(dst, f); err != nil {
		slog.Error("write chunk", "err", err)
		jsonErr(w, "write error", http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{"ok": true, "index": chunkIndex})
}

// POST /api/merge — 合并所有分片为最终文件
func handleMerge(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Hash     string `json:"hash"`
		Filename string `json:"filename"`
		Total    int    `json:"total"`
		FileSize int64  `json:"file_size"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, "invalid request", http.StatusBadRequest)
		return
	}
	if !safeHash(req.Hash) {
		jsonErr(w, "invalid hash", http.StatusBadRequest)
		return
	}
	if req.Total <= 0 || req.Total > 100000 {
		jsonErr(w, "invalid total", http.StatusBadRequest)
		return
	}
	req.Filename = filepath.Base(req.Filename)
	if req.Filename == "" || req.Filename == "." {
		jsonErr(w, "invalid filename", http.StatusBadRequest)
		return
	}

	// Per-hash mutex prevents concurrent merges of the same file
	mu := getMergeMu(req.Hash)
	mu.Lock()
	defer mu.Unlock()

	// Idempotency: already merged?
	if name, ok := idx.get(req.Hash); ok {
		if _, err := os.Stat(filepath.Join(cfg.UploadDir, name)); err == nil {
			jsonOK(w, map[string]any{"ok": true, "filename": name, "size": req.FileSize})
			return
		}
	}

	// Verify all chunks present
	received := uploadedChunks(req.Hash)
	if len(received) != req.Total {
		jsonErr(w, fmt.Sprintf("missing chunks: have %d / %d", len(received), req.Total), http.StatusBadRequest)
		return
	}
	for i := range req.Total {
		if !slices.Contains(received, i) {
			jsonErr(w, fmt.Sprintf("missing chunk %d", i), http.StatusBadRequest)
			return
		}
	}

	// Final filename: <first 16 hex chars of hash><original ext>
	savedName := req.Hash[:16] + filepath.Ext(req.Filename)
	savedPath := filepath.Join(cfg.UploadDir, savedName)

	out, err := os.Create(savedPath)
	if err != nil {
		slog.Error("create merged file", "err", err)
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}

	chunkDir := filepath.Join(cfg.TempDir, req.Hash)
	for i := range req.Total {
		cp := filepath.Join(chunkDir, fmt.Sprintf("chunk_%d", i))
		cf, err := os.Open(cp)
		if err != nil {
			out.Close()
			os.Remove(savedPath)
			jsonErr(w, fmt.Sprintf("open chunk %d failed", i), http.StatusInternalServerError)
			return
		}
		_, copyErr := io.Copy(out, cf)
		cf.Close()
		if copyErr != nil {
			out.Close()
			os.Remove(savedPath)
			jsonErr(w, "merge write failed", http.StatusInternalServerError)
			return
		}
	}
	out.Close()

	if err := idx.set(req.Hash, savedName); err != nil {
		slog.Error("update index", "err", err)
	}
	os.RemoveAll(chunkDir)

	slog.Info("file merged", "name", savedName, "original", req.Filename, "size", req.FileSize)
	jsonOK(w, map[string]any{"ok": true, "filename": savedName, "size": req.FileSize})
}

// GET / — Serve HTML UI
func serveUI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(htmlUI))
}

// ---- Main -----------------------------------------------------------------

func main() {
	if err := loadConfig("config.json"); err != nil {
		slog.Error("load config", "err", err)
		os.Exit(1)
	}
	for _, dir := range []string{cfg.UploadDir, cfg.TempDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			slog.Error("mkdir", "dir", dir, "err", err)
			os.Exit(1)
		}
	}
	idx = newFileIndex(filepath.Join(cfg.UploadDir, ".index.json"))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", serveUI)
	mux.HandleFunc("POST /api/check", handleCheck)
	mux.HandleFunc("GET /api/status", handleStatus)
	mux.HandleFunc("POST /api/chunk", handleChunk)
	mux.HandleFunc("POST /api/merge", handleMerge)

	slog.Info("server started", "addr", cfg.ListenAddr)
	if err := http.ListenAndServe(cfg.ListenAddr, mux); err != nil {
		slog.Error("server failed", "err", err)
		os.Exit(1)
	}
}

// ---- Embedded HTML UI -----------------------------------------------------

const htmlUI = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>文件上传</title>
<style>
*{box-sizing:border-box;margin:0;padding:0}
body{font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;background:#f0f2f5;min-height:100vh;display:flex;align-items:flex-start;justify-content:center;padding:40px 16px}
.card{background:#fff;border-radius:14px;box-shadow:0 2px 16px rgba(0,0,0,.08);padding:32px;width:100%;max-width:680px}
h1{font-size:22px;color:#111;margin-bottom:24px;text-align:center;font-weight:700}
.dz{border:2px dashed #d0d7de;border-radius:10px;padding:48px 24px;text-align:center;cursor:pointer;background:#fafafa;transition:border-color .2s,background .2s;margin-bottom:24px;user-select:none}
.dz:hover,.dz.over{border-color:#4361ee;background:#eef2ff}
.dz-icon{font-size:44px;margin-bottom:10px}
.dz-hint{color:#6b7280;font-size:15px;line-height:1.6}
.dz-hint b{color:#4361ee;cursor:pointer}
.dz-meta{font-size:12px;color:#9ca3af;margin-top:8px}
#fi{display:none}
.list{display:flex;flex-direction:column;gap:10px}
.item{background:#f8fafc;border:1px solid #e2e8f0;border-radius:8px;padding:14px 16px}
.ih{display:flex;justify-content:space-between;align-items:flex-start;margin-bottom:8px;gap:12px}
.iname{font-size:14px;font-weight:500;color:#1e293b;word-break:break-all;flex:1}
.isize{font-size:12px;color:#94a3b8;flex-shrink:0;white-space:nowrap}
.bg{background:#e2e8f0;border-radius:99px;height:6px;overflow:hidden;margin-bottom:6px}
.bar{height:100%;width:0;border-radius:99px;transition:width .25s ease;background:#4361ee}
.bar.ok{background:#10b981}
.bar.err{background:#ef4444}
.bar.instant{background:#f59e0b}
.st{font-size:12px;color:#94a3b8}
.st.ok{color:#10b981}
.st.err{color:#ef4444}
.st.instant{color:#d97706;font-weight:600}
</style>
</head>
<body>
<div class="card">
  <h1>文件上传</h1>
  <div class="dz" id="dz">
    <div class="dz-icon">📂</div>
    <div class="dz-hint">将文件拖拽至此，或 <b id="pick">点击选择文件</b></div>
    <div class="dz-meta">支持断点续传 · 秒传 · 拖拽 · 多文件并发上传</div>
  </div>
  <input type="file" id="fi" multiple>
  <div class="list" id="list"></div>
</div>
<script>
'use strict';
const CHUNK=2*1024*1024;
const dz=document.getElementById('dz');
const fi=document.getElementById('fi');

dz.addEventListener('dragover',e=>{e.preventDefault();dz.classList.add('over');});
dz.addEventListener('dragleave',()=>dz.classList.remove('over'));
dz.addEventListener('drop',e=>{e.preventDefault();dz.classList.remove('over');enqueue(e.dataTransfer.files);});
dz.addEventListener('click',e=>{if(e.target.id!=='pick')fi.click();});
document.getElementById('pick').addEventListener('click',e=>{e.stopPropagation();fi.click();});
fi.addEventListener('change',()=>{enqueue(fi.files);fi.value='';});

function enqueue(files){for(const f of files)uploadFile(f);}

async function sha256(file){
  const buf=await file.arrayBuffer();
	if(globalThis.crypto&&globalThis.crypto.subtle&&typeof globalThis.crypto.subtle.digest==='function'){
		const d=await globalThis.crypto.subtle.digest('SHA-256',buf);
		return bytesToHex(new Uint8Array(d));
	}
	return sha256Fallback(new Uint8Array(buf));
}

function bytesToHex(bytes){
	return Array.from(bytes).map(b=>b.toString(16).padStart(2,'0')).join('');
}

function rotr(v,n){
	return (v>>>n)|(v<<(32-n));
}

function sha256Fallback(bytes){
	const K=[
		0x428a2f98,0x71374491,0xb5c0fbcf,0xe9b5dba5,0x3956c25b,0x59f111f1,0x923f82a4,0xab1c5ed5,
		0xd807aa98,0x12835b01,0x243185be,0x550c7dc3,0x72be5d74,0x80deb1fe,0x9bdc06a7,0xc19bf174,
		0xe49b69c1,0xefbe4786,0x0fc19dc6,0x240ca1cc,0x2de92c6f,0x4a7484aa,0x5cb0a9dc,0x76f988da,
		0x983e5152,0xa831c66d,0xb00327c8,0xbf597fc7,0xc6e00bf3,0xd5a79147,0x06ca6351,0x14292967,
		0x27b70a85,0x2e1b2138,0x4d2c6dfc,0x53380d13,0x650a7354,0x766a0abb,0x81c2c92e,0x92722c85,
		0xa2bfe8a1,0xa81a664b,0xc24b8b70,0xc76c51a3,0xd192e819,0xd6990624,0xf40e3585,0x106aa070,
		0x19a4c116,0x1e376c08,0x2748774c,0x34b0bcb5,0x391c0cb3,0x4ed8aa4a,0x5b9cca4f,0x682e6ff3,
		0x748f82ee,0x78a5636f,0x84c87814,0x8cc70208,0x90befffa,0xa4506ceb,0xbef9a3f7,0xc67178f2
	];
	const H=[
		0x6a09e667,0xbb67ae85,0x3c6ef372,0xa54ff53a,
		0x510e527f,0x9b05688c,0x1f83d9ab,0x5be0cd19
	];
	const padded=new Uint8Array(((bytes.length+9+63)>>6)<<6);
	padded.set(bytes);
	padded[bytes.length]=0x80;

	const bitLenHi=Math.floor(bytes.length/0x20000000);
	const bitLenLo=(bytes.length<<3)>>>0;
	const view=new DataView(padded.buffer);
	view.setUint32(padded.length-8,bitLenHi);
	view.setUint32(padded.length-4,bitLenLo);

	const w=new Uint32Array(64);
	for(let offset=0;offset<padded.length;offset+=64){
		for(let i=0;i<16;i++)w[i]=view.getUint32(offset+i*4);
		for(let i=16;i<64;i++){
			const s0=(rotr(w[i-15],7)^rotr(w[i-15],18)^(w[i-15]>>>3))>>>0;
			const s1=(rotr(w[i-2],17)^rotr(w[i-2],19)^(w[i-2]>>>10))>>>0;
			w[i]=(w[i-16]+s0+w[i-7]+s1)>>>0;
		}

		let a=H[0],b=H[1],c=H[2],d=H[3],e=H[4],f=H[5],g=H[6],h=H[7];
		for(let i=0;i<64;i++){
			const S1=(rotr(e,6)^rotr(e,11)^rotr(e,25))>>>0;
			const ch=((e&f)^((~e)&g))>>>0;
			const temp1=(h+S1+ch+K[i]+w[i])>>>0;
			const S0=(rotr(a,2)^rotr(a,13)^rotr(a,22))>>>0;
			const maj=((a&b)^(a&c)^(b&c))>>>0;
			const temp2=(S0+maj)>>>0;
			h=g;
			g=f;
			f=e;
			e=(d+temp1)>>>0;
			d=c;
			c=b;
			b=a;
			a=(temp1+temp2)>>>0;
		}

		H[0]=(H[0]+a)>>>0;
		H[1]=(H[1]+b)>>>0;
		H[2]=(H[2]+c)>>>0;
		H[3]=(H[3]+d)>>>0;
		H[4]=(H[4]+e)>>>0;
		H[5]=(H[5]+f)>>>0;
		H[6]=(H[6]+g)>>>0;
		H[7]=(H[7]+h)>>>0;
	}

	return H.map(v=>v.toString(16).padStart(8,'0')).join('');
}

function makeItem(file){
  const div=document.createElement('div');
  div.className='item';
  div.innerHTML=
    '<div class="ih"><span class="iname">'+esc(file.name)+'</span>'+
    '<span class="isize">'+fmt(file.size)+'</span></div>'+
    '<div class="bg"><div class="bar"></div></div>'+
    '<div class="st">准备中…</div>';
  document.getElementById('list').prepend(div);
  const bar=div.querySelector('.bar'),st=div.querySelector('.st');
	const startedAt=performance.now();
  let transfer=null;
  return{
    progress(p){bar.style.width=p+'%';},
    setTransfer(uploadedBytes,totalBytes){transfer={uploadedBytes,totalBytes};},
    status(msg,type){
			const parts=[msg,'耗时 '+fmtDuration(performance.now()-startedAt)];
			if(transfer&&transfer.uploadedBytes>0&&transfer.totalBytes>0){
				const elapsedSeconds=Math.max((performance.now()-startedAt)/1000,0.001);
				const speedBytesPerSecond=transfer.uploadedBytes/elapsedSeconds;
				parts.push('速度 '+fmtSpeed(speedBytesPerSecond));
				if(transfer.uploadedBytes<transfer.totalBytes&&speedBytesPerSecond>0){
					const remainMs=(transfer.totalBytes-transfer.uploadedBytes)/speedBytesPerSecond*1000;
					parts.push('剩余 '+fmtDuration(remainMs));
				}
			}
			st.textContent=parts.join(' · ');st.className='st'+(type?' '+type:'');
      if(type==='ok'||type==='instant'){bar.style.width='100%';bar.className='bar '+(type==='instant'?'instant':'ok');}
      if(type==='err')bar.className='bar err';
    }
  };
}

async function uploadFile(file){
  const ui=makeItem(file);
  try{
    ui.status('计算文件哈希…');
    const hash=await sha256(file);

    ui.status('检查秒传…');
    const ck=await post('/api/check',{hash,filename:file.name});
    if(ck.exists){ui.status('⚡ 秒传成功（文件已存在）→ '+ck.filename,'instant');return;}

    const st=await get('/api/status?hash='+hash);
    const done=new Set(st.chunks||[]);
    const total=Math.max(1,Math.ceil(file.size/CHUNK));
		let uploaded=done.size;
		let uploadedBytes=sumUploadedBytes(done,total,file.size);
		ui.setTransfer(uploadedBytes,file.size);
		const pending=[];
		for(let i=0;i<total;i++)if(!done.has(i))pending.push(i);
		if(uploaded>0){
			const resumedPct=Math.round(uploaded/total*100);
			ui.progress(resumedPct);
			ui.status('断点续传中… '+resumedPct+'%（'+uploaded+'/'+total+' 块）');
		}
		await uploadMissingChunksConcurrent({
			file,hash,total,pending,
			onChunkDone:(chunkBytes)=>{
				uploaded++;
				uploadedBytes+=chunkBytes;
				ui.setTransfer(uploadedBytes,file.size);
				const pct=Math.round(uploaded/total*100);
				ui.progress(pct);
				ui.status('上传中… '+pct+'%（'+uploaded+'/'+total+' 块）');
			}
		});

    ui.status('合并文件…');
    const mg=await post('/api/merge',{hash,filename:file.name,total,file_size:file.size});
    if(!mg.ok)throw new Error(mg.error||'合并失败');
    ui.status('✅ 上传完成 → '+mg.filename,'ok');
  }catch(err){ui.status('❌ '+err.message,'err');}
}

async function uploadMissingChunksConcurrent(opts){
	const file=opts.file,hash=opts.hash,total=opts.total,pending=opts.pending;
	const onChunkDone=opts.onChunkDone;
	if(pending.length===0)return;

	// Auto-detect concurrency based on network speed (first 3 chunks)
	const probeSamples=Math.min(3,pending.length);
	let totalProbeTime=0;
	for(let p=0;p<probeSamples;p++){
		const idx=pending[p];
		const start=idx*CHUNK,end=Math.min(start+CHUNK,file.size);
		const fd=new FormData();
		fd.append('hash',hash);
		fd.append('index',idx);
		fd.append('total',total);
		fd.append('chunk',file.slice(start,end));

		const t0=performance.now();
		const r=await fetch('/api/chunk',{method:'POST',body:fd});
		const elapsed=performance.now()-t0;
		totalProbeTime+=elapsed;

		if(!r.ok){
			const e=await r.json().catch(()=>({error:'网络错误'}));
			throw new Error(e.error||'上传分片失败');
		}
		onChunkDone(end-start);
	}

	const avgProbeTime=totalProbeTime/probeSamples;
	let workerCount=8;
	if(avgProbeTime<500)workerCount=12;
	else if(avgProbeTime>1000)workerCount=4;
	workerCount=Math.min(workerCount,pending.length-probeSamples||1);

	let cursor=probeSamples;
	let failedMsg='';

	async function worker(){
		while(true){
			if(failedMsg) return;
			const pos=cursor;
			cursor++;
			if(pos>=pending.length) return;

			const idx=pending[pos];
			const start=idx*CHUNK,end=Math.min(start+CHUNK,file.size);
			const fd=new FormData();
			fd.append('hash',hash);
			fd.append('index',idx);
			fd.append('total',total);
			fd.append('chunk',file.slice(start,end));

			const r=await fetch('/api/chunk',{method:'POST',body:fd});
			if(!r.ok){
				const e=await r.json().catch(()=>({error:'网络错误'}));
				failedMsg=e.error||'上传分片失败';
				return;
			}
			onChunkDone(end-start);
		}
	}

	const workers=[];
	for(let i=0;i<workerCount;i++)workers.push(worker());
	await Promise.all(workers);
	if(failedMsg) throw new Error(failedMsg);
}

async function post(url,body){
  const r=await fetch(url,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)});
  const j=await r.json();if(!r.ok)throw new Error(j.error||r.statusText);return j;
}
async function get(url){
  const r=await fetch(url);const j=await r.json();if(!r.ok)throw new Error(j.error||r.statusText);return j;
}
function fmt(n){
  if(n<1024)return n+' B';if(n<1048576)return(n/1024).toFixed(1)+' KB';
  if(n<1073741824)return(n/1048576).toFixed(1)+' MB';return(n/1073741824).toFixed(2)+' GB';
}
function fmtSpeed(bytesPerSecond){
	return fmt(bytesPerSecond)+'/s';
}
function fmtDuration(ms){
	const totalSeconds=Math.max(0,Math.round(ms/1000));
	const minutes=Math.floor(totalSeconds/60);
	const seconds=totalSeconds%60;
	if(minutes===0)return seconds+' 秒';
	return minutes+' 分 '+seconds+' 秒';
}
function chunkBytesAt(fileSize,index){
	return Math.max(0,Math.min(CHUNK,fileSize-index*CHUNK));
}
function sumUploadedBytes(done,total,fileSize){
	let uploadedBytes=0;
	for(let i=0;i<total;i++)if(done.has(i))uploadedBytes+=chunkBytesAt(fileSize,i);
	return uploadedBytes;
}
function esc(s){return s.replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;');}
</script>
</body>
</html>`
