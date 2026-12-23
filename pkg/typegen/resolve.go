package typegen

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/internal/flong"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/tooling"
	"github.com/holon-sh/om"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/hookartifact"
	"github.com/holon-sh/protocol/runtimecontract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
)

const (
	ContractFile   = "holon-contract.json"
	unversioned    = "0.0.0"
	tscPreamble    = `const p=require("node:path"),cp=require("node:child_process"),r=require("node:module").createRequire(process.cwd()+"/package.json"),pkg=r.resolve("typescript/package.json"),bin=require(pkg).bin,b=p.join(p.dirname(pkg),typeof bin==="string"?bin:bin.tsc),spawn=(args,o={stdio:"inherit"})=>{const res=cp.spawnSync(process.execPath,[b,...args],o);if(res.error)throw res.error;return res},run=(args,cwd)=>spawn(args,cwd?{cwd,stdio:"inherit"}:{stdio:"inherit"}).status??1;`
	tscRunner      = tscPreamble + `process.exit(run(process.argv.slice(1)));`
	tscExtraRunner = tscPreamble + `const fs=require("node:fs"),os=require("node:os"),cr=require("node:crypto");
let ts;try{ts=r("typescript")}catch{}
if(typeof ts?.createProgram==="function"){
const h={getCanonicalFileName:f=>f,getCurrentDirectory:()=>process.cwd(),getNewLine:()=>"\n"},f=ts.findConfigFile(process.cwd(),ts.sys.fileExists);
if(!f)process.exit(run(["--noEmit"]));
const cfg=ts.readConfigFile(f,ts.sys.readFile);
if(cfg.error){process.stdout.write(ts.formatDiagnostics([cfg.error],h));process.exit(2)}
const c=ts.parseJsonConfigFileContent(cfg.config,ts.sys,p.dirname(f)),o={...c.options,noEmit:true,rootDir:undefined},ch=ts.createCompilerHost(o);
ch.useSourceOfProjectReferenceRedirect=()=>true;
const d=[...c.errors,...ts.getPreEmitDiagnostics(ts.createProgram({rootNames:[...new Set([...c.fileNames,...process.argv.slice(1).filter(x=>o.allowJs||!/\.[cm]?js$/i.test(x)).map(x=>p.resolve(x))])],options:o,projectReferences:c.projectReferences,host:ch}))];
if(d.length){process.stdout.write(ts.formatDiagnostics(d,h));process.exit(2)}
process.exit(0);
}
const norm=f=>{try{return fs.realpathSync(f)}catch{return p.resolve(f)}};
const showConfig=args=>{const res=spawn(["--showConfig",...args],{encoding:"utf8",maxBuffer:64*1024*1024});if(res.status!==0){process.stdout.write(res.stdout||"");process.stderr.write(res.stderr||"");throw{code:res.status??1}}return JSON.parse(res.stdout)};
const resolveRefCfg=(baseDir,refPath)=>{const abs=p.resolve(baseDir,refPath);try{if(fs.statSync(abs).isDirectory())return p.join(abs,"tsconfig.json")}catch{}return abs};
const hasOutImport=(cDir,outDir)=>{let pkgDir;for(let d=cDir;;d=p.dirname(d)){try{if(fs.statSync(p.join(d,"package.json")).isFile()){pkgDir=d;break}}catch{}if(p.dirname(d)===d)break}if(!pkgDir)return false;let doc;try{doc=JSON.parse(fs.readFileSync(p.join(pkgDir,"package.json"),"utf8"))}catch{return false}const realC=norm(cDir),realP=norm(pkgDir),absOut=p.resolve(realC,outDir);const walk=v=>{if(typeof v==="string"){if(!v.startsWith("./")&&!v.startsWith("/"))return false;const rel=p.relative(absOut,p.resolve(realP,v));return!rel.startsWith("..")&&!p.isAbsolute(rel)}return Array.isArray(v)?v.some(walk):v&&typeof v==="object"?Object.values(v).some(walk):false};return walk(doc?.imports)||walk(doc?.exports)};
const copyOut=(src,dst,seen=new Set())=>{const r=norm(src);if(seen.has(r))return;seen.add(r);fs.mkdirSync(dst,{recursive:true});let ents=[];try{ents=fs.readdirSync(src)}catch{}for(const e of ents){if(e==="node_modules"||e.startsWith(".holon-tsconfig-"))continue;const s=p.join(src,e),d=p.join(dst,e);try{const st=fs.statSync(s);if(st.isDirectory())copyOut(s,d,seen);else if(st.isFile())fs.copyFileSync(s,d)}catch{}}};
const linkDir=(s,d,skip,omit)=>{let ents=[];try{ents=fs.readdirSync(s)}catch{}for(const ent of ents){if(ent===omit||ent.startsWith(".holon-tsconfig-"))continue;const es=p.join(s,ent),ed=p.join(d,ent);if(es===skip)continue;try{fs.lstatSync(ed);continue}catch{}let isD=false;try{isD=fs.statSync(es).isDirectory()}catch{}try{fs.symlinkSync(es,ed,isD?"junction":"file")}catch{}}};
const expandDir=(root,dstRoot,target,skip,leaf)=>{const segs=p.relative(root,target).split(p.sep).filter(Boolean);let s=root,d=dstRoot;fs.mkdirSync(d,{recursive:true});for(const seg of segs){const ns=p.join(s,seg),nd=p.join(d,seg);try{if(fs.lstatSync(nd).isSymbolicLink())fs.unlinkSync(nd)}catch{}linkDir(s,d,skip,seg);fs.mkdirSync(nd,{recursive:true});s=ns;d=nd}if(leaf)leaf(s,d);else linkDir(s,d,skip)};
let cfgPath;
for(let d=process.cwd();;d=p.dirname(d)){const f=p.join(d,"tsconfig.json");try{if(fs.statSync(f).isFile()){cfgPath=f;break}}catch{}if(p.dirname(d)===d)break}
if(!cfgPath)process.exit(run(["--noEmit"]));
let cfg;
try{cfg=showConfig([])}catch(e){if(e&&typeof e==="object"&&"code" in e)process.exit(e.code);throw e}
const cfgDir=p.dirname(cfgPath),realCfgDir=norm(cfgDir),opts=cfg.compilerOptions||{};
const files=(cfg.files||[]).map(x=>p.resolve(cfgDir,x)),seen=new Set(files.map(norm));
const missing=process.argv.slice(1).filter(x=>opts.allowJs||!/\.[cm]?js$/i.test(x)).map(x=>p.resolve(x)).filter(x=>!seen.has(norm(x)));
if(!missing.length&&!cfg.references?.length)process.exit(run(["--noEmit"]));
const effRoot=opts.rootDir?p.resolve(cfgDir,opts.rootDir):cfgDir;
const outsideRoot=missing.some(f=>{const rel=p.relative(norm(effRoot),norm(f));return rel.startsWith("..")||p.isAbsolute(rel)});
const realOut=opts.outDir?p.resolve(realCfgDir,opts.outDir):"";
const fsRoot=p.parse(realCfgDir).root;
const useMirror=outsideRoot&&!!realOut&&files.length>0&&p.parse(realOut).root===fsRoot&&hasOutImport(cfgDir,opts.outDir);
const tmp=fs.mkdtempSync(p.join(os.tmpdir(),"holon-tsc-")),cleanup=[];
let code=1,cfgIdx=0;
const setInfo=(co,name)=>{if(opts.incremental||opts.composite||opts.tsBuildInfoFile)co.tsBuildInfoFile=p.join(tmp,name+".tsbuildinfo")};
const allocCfg=dir=>{const name=".holon-tsconfig-"+process.pid+"-"+(cfgIdx++)+"-"+cr.randomBytes(4).toString("hex")+".json",f=p.join(dir,name);try{fs.writeFileSync(f,"",{flag:"wx"});cleanup.push(f);return f}catch{const fb=p.join(tmp,name);fs.writeFileSync(fb,"",{flag:"wx"});return fb}};
try{
let mir=null,tmpRoot=null;
if(useMirror){
tmpRoot=p.join(tmp,"fs");
const realTmp=norm(tmp);
expandDir(fsRoot,tmpRoot,realOut,realTmp,copyOut);
expandDir(fsRoot,tmpRoot,realCfgDir,realTmp);
mir=p.join(tmpRoot,p.relative(fsRoot,realCfgDir));
}
const remap=f=>{if(!mir)return f;const real=norm(f),rel=p.relative(realCfgDir,real);return!rel.startsWith("..")&&!p.isAbsolute(rel)?p.join(mir,rel):real};
const refMap=new Map();
let refIdx=0;
const buildRef=refPath=>{const real=norm(refPath);if(refMap.has(real))return refMap.get(real);const rCfg=showConfig(["-p",refPath]),rDir=p.dirname(refPath),rOpts=rCfg.compilerOptions||{},rOut=p.join(tmp,"refs",String(refIdx++)),rCfgFile=allocCfg(remap(rDir)),entry={path:rCfgFile,composite:!!rOpts.composite};refMap.set(real,entry);fs.mkdirSync(rOut,{recursive:true});const rCo={};if(mir&&rOpts.rootDirs?.length)rCo.rootDirs=rOpts.rootDirs.map(x=>remap(p.resolve(rDir,x)));if(rOpts.composite){rCo.noEmit=false;rCo.declaration=true;rCo.emitDeclarationOnly=true;rCo.outDir=rOut;if(rOpts.outFile)rCo.outFile=p.join(rOut,p.basename(rOpts.outFile));else rCo.declarationDir=rOut;rCo.tsBuildInfoFile=p.join(rOut,"tsconfig.tsbuildinfo");rCo.rootDir=remap(rOpts.rootDir?p.resolve(rDir,rOpts.rootDir):rDir)}else{rCo.noEmit=true;if(rOpts.emitDeclarationOnly)rCo.emitDeclarationOnly=false;if(rOpts.incremental||rOpts.tsBuildInfoFile)rCo.tsBuildInfoFile=p.join(rOut,"tsconfig.tsbuildinfo")}const rWrap={extends:refPath,compilerOptions:rCo,files:(rCfg.files||[]).map(x=>remap(p.resolve(rDir,x))),include:[]};if(rCfg.references?.length)rWrap.references=rCfg.references.map(ref=>({...ref,path:buildRef(resolveRefCfg(rDir,ref.path)).path}));fs.writeFileSync(rCfgFile,JSON.stringify(rWrap));return entry};
const refs=(cfg.references||[]).map(ref=>{const built=buildRef(resolveRefCfg(cfgDir,ref.path));return{...ref,path:built.path,_c:built.composite}});
if(refs.length){code=run(["-b",...refs.map(ref=>ref.path)]);if(code!==0)throw{code}}
const docRefs=(files.length?refs:refs.filter(r=>r._c)).map(({_c,...ref})=>ref);
if(mir){
const mirFiles=files.map(remap),mirAll=[...new Set([...mirFiles,...missing.map(remap)])],mirOut=p.join(tmpRoot,p.relative(fsRoot,realOut)),mirRoot=remap(effRoot);
const mirRootDirs=opts.rootDirs?.length?opts.rootDirs.map(x=>remap(p.resolve(cfgDir,x))):null;
const writeMir=(co,list)=>{const cFile=p.join(mir,".holon-m-"+(cfgIdx++)+".json"),doc={extends:cfgPath,compilerOptions:mirRootDirs?{...co,rootDirs:mirRootDirs}:co,files:list,include:[]};if(docRefs.length)doc.references=docRefs;fs.writeFileSync(cFile,JSON.stringify(doc));return cFile};
const step1Co={noEmit:true,outDir:mirOut,rootDir:mirRoot};
setInfo(step1Co,"step1");
code=run(["--noEmit","-p",writeMir(step1Co,mirFiles)],mir);
if(code===0){
const realEff=norm(effRoot),dExt={".mts":".d.mts",".mjs":".d.mts",".cts":".d.cts",".cjs":".d.cts"},jExt={".mts":".mjs",".mjs":".mjs",".cts":".cjs",".cjs":".cjs"};
for(const f of files){if(/\.d\.[cm]?ts$/i.test(f)||!/\.[cm]?[jt]sx?$/i.test(f))continue;const rel=p.relative(realEff,norm(f));if(rel.startsWith("..")||p.isAbsolute(rel))continue;const ext=p.extname(rel),low=ext.toLowerCase(),base=p.join(mirOut,rel.slice(0,-ext.length));for(const suf of [dExt[low]||".d.ts",(dExt[low]||".d.ts")+".map",jExt[low]||".js",(jExt[low]||".js")+".map"])fs.rmSync(base+suf,{force:true})}
const emitCo={noEmit:false,declaration:true,emitDeclarationOnly:true,noEmitOnError:false,outDir:mirOut,declarationDir:mirOut,rootDir:mirRoot};
if(opts.outFile)emitCo.outFile=null;
setInfo(emitCo,"emit");
spawn(["-p",writeMir(emitCo,mirFiles)],{cwd:mir,encoding:"utf8",maxBuffer:64*1024*1024});
const chkCo={noEmit:true,rootDir:null,outDir:null};
if(opts.declarationDir)chkCo.declarationDir=null;
if(opts.outFile)chkCo.outFile=null;
setInfo(chkCo,"check");
code=run(["--noEmit","-p",writeMir(chkCo,mirAll)],mir);
}
}else{
const co={noEmit:true};
setInfo(co,"check");
if(outsideRoot){
if(opts.rootDir)co.rootDir=null;
if(opts.outDir)co.outDir=null;
if(opts.declarationDir)co.declarationDir=null;
if(opts.outFile)co.outFile=null;
}
const cFile=allocCfg(cfgDir),doc={extends:cfgPath,compilerOptions:co,files:[...new Set([...files,...missing])],include:[]};
if(docRefs.length)doc.references=docRefs;
fs.writeFileSync(cFile,JSON.stringify(doc));
code=run(["--noEmit","-p",cFile]);
}
}catch(e){if(e&&typeof e==="object"&&"code" in e)code=e.code;else throw e}finally{for(const f of cleanup)fs.rmSync(f,{force:true});fs.rmSync(tmp,{recursive:true,force:true})}
process.exit(code);`
)

type (
	Finding     = flong.Finding
	SignIn      func(ctx context.Context, resource string) (string, error)
	AppContract func(ctx context.Context, app string) (*Document, error)
)

type Options struct {
	Env            []string
	HTTPClient     *http.Client
	Stdout, Stderr io.Writer
	SignIn         SignIn
	AppContract    AppContract
	Run            func(ctx context.Context, language, toolingDir string, args []string, stdout io.Writer) error
}

func (o Options) defaults() Options {
	o.HTTPClient = cmp.Or(o.HTTPClient, &http.Client{Timeout: 30 * time.Second})
	o.Stdout, o.Stderr = cmp.Or(o.Stdout, io.Discard), cmp.Or(o.Stderr, io.Discard)
	return o
}

type Served struct {
	ServerInfo   json.RawMessage         `json:"serverInfo"`
	Capabilities *mcp.ServerCapabilities `json:"capabilities"`
	Lists        map[string]ServedList   `json:"lists"`
	Vendored     []string                `json:"vendored,omitempty"`
	Undeclared   []string                `json:"undeclared,omitempty"`
}

type ServedList struct {
	Pages []json.RawMessage `json:"pages"`
	Error string            `json:"error,omitempty"`
}

func (s *Served) pages(method string) ([]json.RawMessage, error) {
	list := s.Lists[method]
	if list.Error != "" {
		return nil, errors.New(list.Error)
	}
	return list.Pages, nil
}

type RunnerError struct {
	Status int
	Stderr string
}

func (e *RunnerError) Error() string {
	return fmt.Sprintf("contract runner exited with status %d: %s", e.Status, strings.TrimSpace(e.Stderr))
}

type typeLanguage struct {
	flags           []string
	runner          string
	programs, probe []string
}

var (
	serverTimeout = 30 * time.Second
	typeLanguages = map[string]typeLanguage{
		"typescript": {[]string{"--experimental-vm-modules", "--no-warnings"}, "runner.mjs", []string{"node"}, []string{"-e", "process.exit(Number(process.versions.node.split('.')[0]) < 22 ? 1 : 0)"}},
		"python":     {nil, "extract.py", []string{"python3", "python3.15", "python3.14", "python3.13", "python3.12", "python3.11"}, []string{"-I", "-c", "import sys; sys.exit(sys.version_info < (3, 11))"}},
	}
	nodePermissionFlags sync.Map
)

func RunnerCommand(language, dir string, readRoots ...string) []string {
	return runnerCommand(language, dir, "--permission", readRoots...)
}

func runnerCommand(language, dir, permFlag string, readRoots ...string) []string {
	var args []string
	if language == "typescript" {
		args = append(args, permFlag, "--disallow-code-generation-from-strings")
		for _, root := range outermostRoots(append([]string{dir}, readRoots...)) {
			args = append(args, "--allow-fs-read="+root)
		}
	}
	return append(append(args, typeLanguages[language].flags...), filepath.Join(dir, typeLanguages[language].runner))
}

// outermostRoots drops the roots inside another root: Node.js denies reading a directory granted after one it contains.
func outermostRoots(roots []string) []string {
	var outermost []string
	for _, root := range roots {
		if root == "" || slices.ContainsFunc(outermost, func(kept string) bool { return lexicallyInside(root, kept) }) {
			continue
		}
		outermost = append(slices.DeleteFunc(outermost, func(kept string) bool { return lexicallyInside(kept, root) }), root)
	}
	return outermost
}

func nodePermissionFlag(ctx context.Context, program string) (string, error) {
	key, _ := exec.LookPath(program)
	key = cmp.Or(key, program)
	if cached, ok := nodePermissionFlags.Load(key); ok {
		return cached.(string), nil
	}
	for _, flag := range []string{"--permission", "--experimental-permission"} {
		cmd := exec.CommandContext(ctx, program, flag, "--disallow-code-generation-from-strings", "-e", "")
		cmd.Env = []string{"TZ=UTC"}
		if cmd.Run() == nil {
			nodePermissionFlags.Store(key, flag)
			return flag, nil
		}
	}
	return "", cmp.Or(ctx.Err(), fmt.Errorf("%s does not support Node.js --permission; install Node 22 or newer", program))
}

func evalPath(p string) string {
	real, _ := filepath.EvalSymlinks(p)
	return real
}

func projectScope(dir string) string {
	if root := CheckoutRoot(dir); root != "" {
		return root
	}
	home, _ := os.UserHomeDir()
	stops := []string{filepath.Clean(os.TempDir()), evalPath(os.TempDir()), home, evalPath(home)}
	scope := dir
	for d := filepath.Dir(dir); d != filepath.Dir(d) && !slices.Contains(stops, d); d = filepath.Dir(d) {
		if IsFile(filepath.Join(d, "tsconfig.json")) || IsFile(filepath.Join(d, "package.json")) {
			scope = d
		}
	}
	return scope
}

func sandboxReadRoots(toolingDir, origin string) []string {
	var roots []string
	seen, visited := map[string]bool{}, map[string]bool{}
	add := func(p string) {
		for _, path := range []string{p, evalPath(p)} {
			if path != "" && !seen[path] {
				seen[path] = true
				roots = append(roots, path)
			}
		}
	}
	addChain := func(p string) {
		for range 16 {
			add(p)
			target, err := os.Readlink(p)
			if err != nil {
				return
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(p), target)
			}
			p = filepath.Clean(target)
		}
	}
	var walkNodeModules func(start, scope string)
	checkPkg := func(p string, mode os.FileMode) {
		if mode&os.ModeSymlink == 0 {
			return
		}
		target := evalPath(p)
		if target == "" || !IsFile(filepath.Join(target, "package.json")) {
			return
		}
		addChain(p)
		for d := filepath.Dir(target); d != filepath.Dir(d); d = filepath.Dir(d) {
			if filepath.Base(d) == "node_modules" {
				add(d)
				break
			}
		}
		walkNodeModules(target, projectScope(target))
	}
	walkNodeModules = func(start, scope string) {
		for d := start; ; d = filepath.Dir(d) {
			nm := filepath.Join(d, "node_modules")
			if realNM := evalPath(nm); realNM != "" && filepath.Base(realNM) == "node_modules" && !visited[realNM] {
				visited[realNM] = true
				addChain(nm)
				entries, _ := os.ReadDir(realNM)
				for _, entry := range entries {
					p := filepath.Join(realNM, entry.Name())
					if strings.HasPrefix(entry.Name(), "@") && entry.IsDir() {
						scoped, _ := os.ReadDir(p)
						for _, sub := range scoped {
							checkPkg(filepath.Join(p, sub.Name()), sub.Type())
						}
					} else {
						checkPkg(p, entry.Type())
					}
				}
			}
			if d == scope || filepath.Dir(d) == d {
				break
			}
		}
	}
	add(toolingDir)
	resolved := cmp.Or(evalPath(origin), origin)
	scope := projectScope(resolved)
	add(origin)
	add(scope)
	walkNodeModules(resolved, scope)
	return roots
}

type CheckSpec struct {
	Language  string
	Entry     string
	Extra     []string
	HasConfig bool
	DevNull   string
}

func HookFiles(dir, language string) []string {
	hooks, err := hookartifact.Discover(os.DirFS(dir))
	if err != nil {
		return nil
	}
	var files []string
	for _, h := range hooks {
		if language == "python" && h.Runtime == "python" || language == "typescript" && h.Runtime == "node" {
			files = append(files, h.Path)
		}
	}
	return files
}

func CheckArgs(spec CheckSpec) []string {
	if spec.Language == "python" {
		args := []string{"-P", "-m", "mypy", "--no-incremental", "--cache-dir", spec.DevNull, "--check-untyped-defs", "--explicit-package-bases", "--exclude", `/(\.venv|venv|node_modules)/`}
		if spec.Entry == "" && len(spec.Extra) == 0 {
			return append(args, ".")
		}
		if spec.Entry != "" {
			args = append(args, spec.Entry)
		}
		return append(args, spec.Extra...)
	}
	if spec.HasConfig && len(spec.Extra) > 0 {
		return slices.Concat([]string{"-e", tscExtraRunner, "--"}, spec.Extra)
	}
	args := []string{"-e", tscRunner, "--", "--noEmit"}
	if !spec.HasConfig {
		args = append(args, "--strict", "--skipLibCheck", "--allowJs", "--target", "ES2023", "--module", "NodeNext", "--moduleResolution", "NodeNext", "--allowImportingTsExtensions", spec.Entry)
		args = append(args, spec.Extra...)
	}
	return args
}

func (l typeLanguage) localProgram(ctx context.Context) (string, error) {
	for _, program := range l.programs {
		cmd := exec.CommandContext(ctx, program, l.probe...)
		if program == "node" {
			cmd.Env = []string{"TZ=UTC"}
		}
		if cmd.Run() == nil {
			return program, nil
		}
	}
	return "", cmp.Or(ctx.Err(), fmt.Errorf("install a supported interpreter (%s)", strings.Join(l.programs, ", ")))
}

type missingPackage struct{ language, name, diagnostic string }

func (m *missingPackage) Error() string {
	name, hint := m.name, "install the application's dependencies"
	if m.language == "python" {
		if name == "holon" {
			name = PythonRuntime + " (Python module holon)"
		}
		hint += " (for example, run uv sync)"
	}
	return fmt.Sprintf("%s is not installed; %s", name, hint)
}

func withTooling(fn func(dir string) error) error {
	root, err := os.MkdirTemp("", "holon-types-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	if err := tooling.Unpack(root); err != nil {
		return err
	}
	return fn(root)
}

type preparedSource struct {
	origin, entry string
	metadata      *Metadata
	server        *mcpregistry.Descriptor
}

func (s *preparedSource) language() string { return entryLanguages[filepath.Ext(s.entry)] }

func (s *preparedSource) extract(result *Served) error {
	contract, err := listCatalog(result.Capabilities, result.pages)
	if err != nil {
		return fmt.Errorf("%s: %w", s.origin, err)
	}
	s.metadata.Schema = contract
	if s.metadata.Identity == (Identity{}) {
		descriptor, err := parseDescriptor(result.ServerInfo)
		if err != nil {
			return fmt.Errorf("%s: %w; declare the server's name, version and description in its MCP constructor, or add a server.json", s.origin, err)
		}
		s.metadata.Identity, s.server = Identity{Name: descriptor.Name, Version: descriptor.Version}, descriptor
	}
	return nil
}

func parseContractFile(p string, data []byte) (*Document, error) {
	doc, err := ParseDocument(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	if doc.Schema == nil {
		return nil, fmt.Errorf("%s has no contract", p)
	}
	return doc, nil
}

func readCommittedContract(dir string, identity Identity) (*Document, error) {
	p := filepath.Join(dir, ContractFile)
	data, err := readOptional(p)
	if err != nil || data == nil {
		return nil, err
	}
	doc, err := parseContractFile(p, data)
	if err != nil {
		return nil, err
	}
	if identity != (Identity{}) && doc.Identity != identity {
		return nil, fmt.Errorf("%s describes %s but server.json names %s", p, doc.Identity, identity)
	}
	return doc, nil
}

func isContractJSON(p string, data []byte) bool {
	if !strings.EqualFold(filepath.Ext(p), ".json") {
		return false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) == nil {
		if _, ok := top["openapi"]; ok {
			return false
		}
		if _, ok := top["swagger"]; ok {
			return false
		}
		if _, ok := top["identity"]; ok {
			return true
		}
	}
	return filepath.Base(p) == ContractFile
}

func extractSources(ctx context.Context, sources []*preparedSource, o Options, drift bool) error {
	type job struct {
		src       *preparedSource
		committed *Document
		served    *Served
		err       error
	}
	var jobs []job
	for _, s := range sources {
		if s.language() == "go" || s.metadata.Schema != nil {
			continue
		}
		doc, err := readCommittedContract(s.origin, s.metadata.Identity)
		if err != nil {
			return err
		}
		jobs = append(jobs, job{src: s, committed: doc})
	}
	if len(jobs) == 0 {
		return nil
	}
	if err := withTooling(func(dir string) error {
		var group sync.WaitGroup
		for i := range jobs {
			group.Go(func() { jobs[i].served, jobs[i].err = runServer(ctx, dir, jobs[i].src, o) })
		}
		group.Wait()
		return nil
	}); err != nil {
		return err
	}
	for _, j := range jobs {
		s := j.src
		if missing, ok := errors.AsType[*missingPackage](j.err); ok {
			if j.committed == nil {
				return fmt.Errorf("%s: %s, or commit its contract (holon types generate --contract %s -o %s)\n%s", s.origin, missing, s.origin, filepath.Join(s.origin, ContractFile), missing.diagnostic)
			}
			s.metadata.Identity, s.metadata.Schema = j.committed.Identity, j.committed.Schema
			continue
		}
		if j.err != nil {
			return j.err
		}
		if err := s.extract(j.served); err != nil {
			return err
		}
		if drift && j.committed != nil && len(Changes(j.committed.Metadata, s.metadata))+len(Changes(s.metadata, j.committed.Metadata)) != 0 {
			contract := filepath.Join(s.origin, ContractFile)
			return fmt.Errorf("%s is stale: the server answers a different contract; regenerate it with holon types generate --contract %s -o %s", contract, s.origin, contract)
		}
	}
	return nil
}

func runServer(ctx context.Context, toolingDir string, s *preparedSource, o Options) (*Served, error) {
	language, target, name, text := s.language(), TargetPy, pythonModule, pythonEmpty
	if language == "typescript" {
		target = TargetTS
		files, _ := typeScriptSlot(target, Identity{"holon-contract", unversioned}, "", "", nil)
		name, text = typeScriptModule, string(files[typeScriptModule])
	}
	args := append([]string{s.origin, s.entry, encoded(clientExtensions), encoded(map[string]string{path.Join(slots[target].directory, name): text})}, runtimecontract.CatalogMethods...)
	var stdout bytes.Buffer
	var err error
	if o.Run != nil {
		err = o.Run(ctx, language, toolingDir, args, &stdout)
	} else {
		err = runLocal(ctx, toolingDir, language, args, &stdout, o.Env)
	}
	if failed, ok := errors.AsType[*RunnerError](err); ok && failed.Status == 3 {
		lines := strings.Split(strings.TrimRight(failed.Stderr, "\n"), "\n")
		return nil, &missingPackage{language: language, name: lines[len(lines)-1], diagnostic: strings.Join(lines[:len(lines)-1], "\n")}
	} else if ok && failed.Status == 2 {
		return nil, fmt.Errorf("%s: %s", s.origin, strings.TrimSpace(failed.Stderr))
	} else if err != nil {
		return nil, fmt.Errorf("%s: %w", s.origin, err)
	}
	result := &Served{}
	if err := json.Unmarshal(stdout.Bytes(), result); err != nil {
		return nil, fmt.Errorf("%s: the contract runner printed no answers: %w", s.origin, err)
	}
	return result, nil
}

func runLocal(ctx context.Context, toolingDir, language string, args []string, stdout io.Writer, env []string) error {
	l := typeLanguages[language]
	run := func(program string) error {
		limited, cancel := context.WithTimeout(ctx, serverTimeout)
		defer cancel()
		var stderr bytes.Buffer
		dir, runArgs, runEnv, permFlag := filepath.Join(toolingDir, language), args, commandenv.Environ(env), "--permission"
		var readRoots []string
		if language == "typescript" {
			var err error
			if permFlag, err = nodePermissionFlag(ctx, program); err != nil {
				return err
			}
			dir = cmp.Or(evalPath(dir), dir)
			runArgs = slices.Clone(args)
			runArgs[0] = cmp.Or(evalPath(args[0]), args[0])
			readRoots = sandboxReadRoots(dir, runArgs[0])
			runEnv = []string{"TZ=UTC"}
		}
		err := commandenv.RunStreaming(limited, "", program, slices.Concat(runnerCommand(language, dir, permFlag, readRoots...), runArgs), runEnv, stdout, &stderr)
		if errors.Is(limited.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("%s: no catalog within %s", args[1], serverTimeout)
		}
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return &RunnerError{Status: exit.ExitCode(), Stderr: stderr.String()}
		}
		return err
	}
	if language == "python" {
		if own := pythonEnvironment(args[0]); own != "" && exec.CommandContext(ctx, own, l.probe...).Run() == nil {
			err := run(own)
			if failed, ok := errors.AsType[*RunnerError](err); !ok || failed.Status != 3 ||
				!strings.HasSuffix(failed.Stderr, "\nmcp\n") && !strings.HasSuffix(failed.Stderr, "\npydantic\n") {
				return err
			}
		}
	}
	program, err := l.localProgram(ctx)
	if err != nil {
		return err
	}
	return run(program)
}

func Check(ctx context.Context, c Consumer, options Options) error {
	o, dir := options.defaults(), c.Dir
	if serverDir := cmp.Or(c.Server.Dir, dir); serverDir != "" {
		if err := checkTypeScriptServerPackage(ctx, serverDir, o); err != nil {
			return err
		}
	}
	var languages []string
	for _, target := range c.Targets {
		language := string(slots[target].language)
		if _, ok := typeLanguages[language]; !ok {
			continue
		}
		if pkg, ok := NodePackages[target]; ok {
			if err := installedRuntime(dir, pkg); err != nil {
				return err
			}
		}
		if files, err := readSlot(dir, target); err != nil || len(files) == 0 {
			return fmt.Errorf("%s has no generated clients; run holon types generate", slotDirectory(dir, target))
		}
		languages = append(languages, language)
	}
	if len(languages) == 0 {
		return fmt.Errorf("%s: Go clients are generated; run go test ./... to check the project", dir)
	}
	hasConfig := findUp(dir, "tsconfig.json") != ""
	slices.Sort(languages)
	for _, language := range slices.Compact(languages) {
		if language == "typescript" && !hasConfig {
			return fmt.Errorf("%s: no tsconfig.json here or in a parent directory; checking a project needs one", dir)
		}
		l, program := typeLanguages[language], ""
		if language == "python" {
			program = pythonEnvironment(dir)
		}
		if program == "" {
			var err error
			if program, err = l.localProgram(ctx); err != nil {
				return err
			}
		}
		var extra []string
		if language == "typescript" {
			extra = HookFiles(dir, language)
		}
		if err := commandenv.RunStreaming(ctx, dir, program, CheckArgs(CheckSpec{Language: language, Extra: extra, HasConfig: hasConfig, DevNull: os.DevNull}), append(commandenv.Environ(o.Env), "PYTHONDONTWRITEBYTECODE=1"), o.Stdout, o.Stderr); err != nil {
			return fmt.Errorf("%s does not type-check against its typed contracts: %w", filepath.Base(dir), err)
		}
	}
	fmt.Fprintf(o.Stdout, "%s: typed contracts check passed.\n", filepath.Base(dir))
	return nil
}

func pythonEnvironment(dir string) string {
	if python := findUp(dir, filepath.Join(".venv", "bin", "python"), filepath.Join("venv", "bin", "python")); python != "" {
		return python
	}
	if active := os.Getenv("VIRTUAL_ENV"); active != "" {
		if python := filepath.Join(active, "bin", "python"); IsFile(python) {
			return python
		}
	}
	return ""
}

type ListedTools map[string]bool

func (l ListedTools) Decode(page []json.RawMessage) ([]*mcp.Tool, error) {
	decoded, _, err := l.check(page)
	return decoded, err
}

func (l ListedTools) check(page []json.RawMessage) ([]*mcp.Tool, []Finding, error) {
	decoded, refused := make([]*mcp.Tool, 0, len(page)), error(nil)
	for _, raw := range page {
		var tool struct {
			mcp.Tool
			InputSchema  json.RawMessage `json:"inputSchema"`
			OutputSchema json.RawMessage `json:"outputSchema"`
		}
		if refused = json.Unmarshal(raw, &tool); refused != nil {
			break
		}
		decoded = append(decoded, &tool.Tool)
		if l[tool.Name] {
			refused = fmt.Errorf("tool %s is listed twice", tool.Name)
			break
		}
		l[tool.Name] = true
		tool.Tool.InputSchema = tool.InputSchema
		if tool.OutputSchema != nil {
			tool.Tool.OutputSchema = tool.OutputSchema
		}
	}
	findings, err := flong.Check(page[:len(decoded)])
	if err := cmp.Or(err, refused); err != nil {
		return nil, nil, err
	}
	return decoded, findings, nil
}

func (s *Served) Check(descriptor *mcpregistry.Descriptor, rules map[string]protocol.AccessRule) ([]Finding, error) {
	listed, findings := ListedTools{}, []Finding{}
	if descriptor != nil && descriptor.Name != "" {
		var info struct{ Name string }
		if json.Unmarshal(s.ServerInfo, &info) == nil && info.Name != "" && info.Name != descriptor.Name {
			findings = append(findings, Finding{Message: fmt.Sprintf("server.json names %s, but the server names itself %s", descriptor.Name, info.Name)})
		}
	}
	if s.Capabilities == nil || s.Capabilities.Tools != nil {
		pages, err := s.pages("tools/list")
		if err != nil {
			return nil, err
		}
		for _, data := range pages {
			var page struct{ Tools []json.RawMessage }
			if err := json.Unmarshal(data, &page); err != nil {
				return nil, fmt.Errorf("tools/list: %w", err)
			}
			_, found, err := listed.check(page.Tools)
			if err != nil {
				return nil, err
			}
			findings = append(findings, found...)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(rules)) {
		if !listed[name] {
			return nil, fmt.Errorf("access.tools[%s] names a tool the app does not list", name)
		}
	}
	return findings, nil
}

func Findings(ctx context.Context, server Path, options Options) ([]Finding, error) {
	origin, entry, err := serverEntry(server.Dir)
	source := &preparedSource{origin: origin, entry: entry}
	if err != nil || source.language() == "go" {
		return nil, err
	}
	descriptor, err := Descriptor(origin)
	if err != nil {
		return nil, err
	}
	var served *Served
	err = withTooling(func(dir string) error {
		served, err = runServer(ctx, dir, source, options.defaults())
		return err
	})
	if err != nil {
		return nil, err
	}
	findings, err := served.Check(descriptor, nil)
	if err != nil {
		return nil, err
	}
	if descriptor != nil && descriptor.Binding {
		contract, err := listCatalog(&mcp.ServerCapabilities{Tools: cmp.Or(served.Capabilities, &mcp.ServerCapabilities{}).Tools}, served.pages)
		if err == nil {
			err = ValidateBinding(contract)
		}
		if err != nil {
			return nil, err
		}
	}
	if source.language() == "typescript" {
		if err := served.CheckNodePackages(origin); err != nil {
			return nil, err
		}
	}
	return findings, nil
}

func (s *Served) CheckNodePackages(label string) error {
	if len(s.Vendored) > 0 {
		return fmt.Errorf("%s: %s is not installed; add it to package.json and install dependencies", label, strings.Join(s.Vendored, ", "))
	}
	if len(s.Undeclared) > 0 {
		return fmt.Errorf("%s: undeclared dependency %s", label, strings.Join(s.Undeclared, ", "))
	}
	return nil
}

func checkTypeScriptServerPackage(ctx context.Context, serverDir string, o Options) error {
	origin, entry, err := serverEntry(serverDir)
	if err != nil || entryLanguages[filepath.Ext(entry)] != "typescript" {
		return nil
	}
	var stdout bytes.Buffer
	if err := withTooling(func(dir string) error {
		return runLocal(ctx, dir, "typescript", []string{origin, entry, "--imports"}, &stdout, o.Env)
	}); err != nil {
		return err
	}
	var served Served
	if err := json.Unmarshal(stdout.Bytes(), &served); err != nil {
		return err
	}
	return served.CheckNodePackages(origin)
}

func ResolveDocument(ctx context.Context, source Source, options Options) (*Document, error) {
	o := options.defaults()
	switch server := source.Server.(type) {
	case Path:
		prepared, err := prepareSource(server, true)
		if err != nil {
			return nil, err
		}
		if prepared.language() == "go" && prepared.metadata.Schema == nil {
			return nil, fmt.Errorf("%s: Go server contracts are not statically extracted", server)
		}
		if err := extractSources(ctx, []*preparedSource{prepared}, o, false); err != nil {
			return nil, err
		}
		return NewDocument(prepared.metadata)
	case Registry:
		return resolveRegistry(ctx, server, o)
	case Endpoint:
		return liveContract(ctx, string(server), nil, endpointClient(source.Alias, server, o))
	case OpenAPI:
		return compileOpenAPI(ctx, server)
	case Installed:
		if o.AppContract == nil {
			return nil, fmt.Errorf("dependency %s %w", server, ErrNoServer)
		}
		return o.AppContract(ctx, string(server))
	}
	return source.Server.(*Document), nil
}

func Connect(ctx context.Context, source Source, options Options) (*mcp.ClientSession, error) {
	o := options.defaults()
	location, client := "", o.HTTPClient
	switch server := source.Server.(type) {
	case Endpoint:
		location, client = string(server), endpointClient(source.Alias, server, o)
	case Registry:
		d, err := mcpregistry.Fetch(ctx, o.HTTPClient, protocol.RegistryRef(server))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", server, err)
		}
		if location = d.StreamableRemote(); location == "" {
			return nil, fmt.Errorf("%s publishes no streamable-http remote to connect to", server)
		}
		fmt.Fprintf(o.Stderr, "%s: connecting to its remote %s\n", server, location)
	}
	session := *client
	session.Timeout = 0
	if client.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, client.Timeout)
		defer cancel()
	}
	return dial(ctx, location, &session)
}

func dial(ctx context.Context, location string, client *http.Client) (*mcp.ClientSession, error) {
	if err := mcpregistry.ValidateEndpoint(location); err != nil {
		return nil, err
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "holon", Version: "0.0.1"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{Extensions: clientExtensions}})
	if err := mcp.AddSendingCustomMethod[*listEventsParams, *listEventsResult](c, "events/list"); err != nil {
		return nil, err
	}
	session, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: location, HTTPClient: client, DisableStandaloneSSE: true}, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", location, err)
	}
	return session, nil
}

func compileOpenAPI(ctx context.Context, p OpenAPI) (*Document, error) {
	data, err := os.ReadFile(string(p))
	if err != nil {
		return nil, err
	}
	if isContractJSON(string(p), data) {
		return parseContractFile(string(p), data)
	}
	compiled, err := om.Compile(ctx, om.OpenAPI{Data: data})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	server, options, err := compiled.Document.Implementation()
	if err != nil {
		return nil, err
	}
	contract, err := listCatalog(options.Capabilities, func(string) ([]json.RawMessage, error) {
		return paged(func(cursor string) (any, error) { return compiled.Document.Tools(cursor) })
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return NewDocument(&Metadata{Identity: Identity{Name: server.Name, Version: cmp.Or(server.Version, unversioned)}, Schema: contract})
}

func endpointClient(alias string, location Endpoint, o Options) *http.Client {
	endpoint, _ := url.Parse(string(location))
	transport := &endpointTransport{RoundTripper: cmp.Or(o.HTTPClient.Transport, http.DefaultTransport), origin: endpoint.Scheme + "://" + endpoint.Host, resource: string(location), signIn: o.SignIn}
	if alias != "" {
		transport.variable = strings.TrimSuffix(protocol.DependencyEnvName(alias), "_URL") + "_TOKEN"
		transport.token = cmp.Or(commandenv.Value(o.Env, transport.variable), os.Getenv(transport.variable))
	}
	client := *o.HTTPClient
	client.Transport = transport
	return &client
}

type endpointTransport struct {
	http.RoundTripper
	origin, resource, variable string
	signIn                     SignIn
	mu                         sync.Mutex
	token                      string
	refusal                    error
}

func (t *endpointTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	t.mu.Lock()
	token, refusal := t.token, t.refusal
	t.mu.Unlock()
	if refusal != nil {
		return nil, refusal
	}
	refuse := func(err error) error { t.mu.Lock(); defer t.mu.Unlock(); t.refusal = err; return err }
	send := func(req *http.Request, tok string) (*http.Response, bool, error) {
		resp, err := t.RoundTripper.RoundTrip(clientutil.Bearer(req, t.origin, tok))
		denied := err == nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden)
		if denied {
			_ = resp.Body.Close()
		}
		return resp, denied, err
	}
	response, denied, err := send(request, token)
	if !denied {
		return response, err
	}
	from := t.variable
	if token == "" && t.signIn != nil {
		if token, err = t.signIn(request.Context(), t.resource); err != nil {
			return nil, refuse(err)
		}
		if token != "" {
			from = "signing in"
			t.mu.Lock()
			t.token = token
			t.mu.Unlock()
			retry := request.Clone(request.Context())
			if request.GetBody != nil {
				if retry.Body, err = request.GetBody(); err != nil {
					return nil, err
				}
			}
			if response, denied, err = send(retry, token); !denied {
				return response, err
			}
		}
	}
	hint := "if it needs a token, write ALIAS=URL and set ALIAS_MCP_TOKEN"
	switch {
	case token != "":
		hint = "the token came from " + from
	case t.variable != "":
		hint = "if it needs a token, set " + t.variable
	}
	return nil, refuse(fmt.Errorf("server refused the request with HTTP %d; %s", response.StatusCode, hint))
}

func resolveRegistry(ctx context.Context, ref Registry, o Options) (doc *Document, err error) {
	label := ref.String()
	defer func() {
		if err != nil {
			err = fmt.Errorf("%s: %w", label, err)
		}
	}()
	d, err := mcpregistry.Fetch(ctx, o.HTTPClient, protocol.RegistryRef(ref))
	if err != nil {
		return nil, err
	}
	identity := Identity{Name: d.Name, Version: d.Version}
	if i := slices.IndexFunc(d.Packages, func(p mcpregistry.Package) bool { return p.RegistryType == "oci" }); i >= 0 {
		id := d.Packages[i].Identifier
		repo, err := ImageRepository(id, o.Env, o.HTTPClient)
		var metadata *Document
		if err == nil {
			desc, rErr := repo.Resolve(ctx, id)
			if rErr != nil {
				err = fmt.Errorf("resolve dependency contract for %s: %w", id, rErr)
			} else {
				metadata, err = ReadDocument(ctx, repo, desc)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("package %s: %w", id, err)
		}
		if metadata != nil {
			if metadata.Identity != identity {
				return nil, fmt.Errorf("its contract document belongs to %s", metadata.Identity)
			}
			return metadata, nil
		}
	}
	if location := d.StreamableRemote(); location != "" {
		return liveContract(ctx, location, &identity, o.HTTPClient)
	}
	return nil, errors.New("publishes neither an OCI package with a contract nor a streamable-http remote")
}

func ImageRepository(image string, env []string, client *http.Client) (*remote.Repository, error) {
	named, err := ociimage.Parse(image)
	if err != nil {
		return nil, err
	}
	repo, err := remote.NewRepository(named.Name())
	if err != nil {
		return nil, err
	}
	cred, err := DockerCredential(env)
	if err != nil {
		return nil, err
	}
	repo.Client = &auth.Client{Client: client, Cache: auth.NewCache(), Credential: cred}
	return repo, nil
}

func DockerCredential(env []string) (auth.CredentialFunc, error) {
	env = commandenv.Environ(env)
	configDir := commandenv.Value(env, "DOCKER_CONFIG")
	if configDir == "" {
		home := commandenv.Value(env, "HOME")
		if home == "" {
			var err error
			if home, err = os.UserHomeDir(); err != nil {
				return nil, err
			}
		}
		configDir = filepath.Join(home, ".docker")
	}
	store, err := credentials.NewStore(filepath.Join(configDir, "config.json"), credentials.StoreOptions{})
	if err != nil {
		return nil, fmt.Errorf("read source registry credentials: %w", err)
	}
	return credentials.Credential(store), nil
}

func ReadDocument(ctx context.Context, repository *remote.Repository, descriptor ocispec.Descriptor) (*Document, error) {
	if !ociimage.IsIndexType(descriptor.MediaType) {
		return nil, nil
	}
	var index ocispec.Index
	if err := ociimage.FetchJSON(ctx, repository, descriptor, &index); err != nil {
		return nil, err
	}
	if ref := index.Annotations[ociimage.DigestAnnotation]; ref != "" {
		return FetchDocument(ctx, repository.Blobs(), ref)
	}
	return nil, nil
}

func liveContract(ctx context.Context, location string, identity *Identity, client *http.Client) (*Document, error) {
	own, cancel := context.WithCancel(ctx)
	defer cancel()
	session, err := dial(own, location, client)
	if err != nil {
		return nil, err
	}
	defer func() { _ = session.Close() }()
	init := session.InitializeResult()
	contract, err := listCatalog(init.Capabilities, func(method string) ([]json.RawMessage, error) {
		return paged(func(cursor string) (any, error) {
			switch method {
			case "tools/list":
				return session.ListTools(own, &mcp.ListToolsParams{Cursor: cursor})
			case "resources/list":
				return session.ListResources(own, &mcp.ListResourcesParams{Cursor: cursor})
			}
			return mcp.CallCustomMethod[*listEventsParams, *listEventsResult](own, session, method, &listEventsParams{Cursor: cursor})
		})
	})
	if err != nil {
		return nil, err
	}
	id := Identity{}
	if identity != nil {
		id = *identity
	} else if info := cmp.Or(init.ServerInfo, &mcp.Implementation{}); info.Name != "" {
		id = Identity{Name: info.Name, Version: cmp.Or(info.Version, unversioned)}
	} else {
		return nil, fmt.Errorf("%s: the server does not report its name; give the client an alias", location)
	}
	doc, err := NewDocument(&Metadata{Identity: id, Schema: contract})
	if err != nil && identity == nil {
		return nil, fmt.Errorf("%s: %w; give the client an alias", location, err)
	}
	return doc, err
}

type preparedConsumer struct {
	Consumer
	server   *preparedSource
	packages map[string]map[string][]byte
	document *Document
}

type Prepared struct {
	consumers []*preparedConsumer
	documents map[string]*Document
}

func (p *Prepared) consumer(name string) *preparedConsumer {
	if i := slices.IndexFunc(p.consumers, func(c *preparedConsumer) bool { return c.Name == name }); i >= 0 {
		return p.consumers[i]
	}
	return nil
}

func (p *Prepared) Documents() map[string]*Document { return maps.Clone(p.documents) }

func (p *Prepared) Metadata() map[string]*Metadata {
	result := map[string]*Metadata{}
	for _, c := range p.consumers {
		result[c.Name] = c.document.Metadata
	}
	return result
}

func (p *Prepared) Servers() map[string]*mcpregistry.Descriptor {
	result := map[string]*mcpregistry.Descriptor{}
	for _, c := range p.consumers {
		if c.server != nil {
			result[c.Name] = c.server.server
		}
	}
	return result
}

func (p *Prepared) CheckEntry(consumer string) (entry, language string, ok bool) {
	c := p.consumer(consumer)
	if c == nil || c.server == nil || c.server.metadata.Schema == nil {
		return "", "", false
	}
	entry, _ = filepath.Rel(c.Dir, filepath.Join(c.server.origin, c.server.entry))
	return filepath.ToSlash(entry), c.server.language(), true
}

func prepareSource(p Path, snapshot bool) (*preparedSource, error) {
	origin, entry, err := serverEntry(p.Dir)
	if err != nil {
		info, statErr := os.Stat(p.Dir)
		if statErr != nil || !info.IsDir() || !IsFile(filepath.Join(p.Dir, ContractFile)) {
			return nil, err
		}
		if found, entryErr := SourceEntry(p.Dir); entryErr != nil || found != "" {
			return nil, err
		}
		origin = p.Dir
	}
	s := &preparedSource{origin: origin, entry: entry, metadata: &Metadata{}}
	descriptor, err := Descriptor(origin)
	switch {
	case err != nil:
		return nil, err
	case descriptor != nil:
		s.metadata.Identity, s.server = Identity{Name: descriptor.Name, Version: descriptor.Version}, descriptor
	case s.language() == "go":
		return nil, fmt.Errorf("%s: a Go server source needs a server.json beside its entry", origin)
	}
	switch {
	case entry == "":
		doc, docErr := readCommittedContract(origin, s.metadata.Identity)
		if docErr != nil {
			return nil, docErr
		}
		s.metadata = doc.Metadata
	case p.Served != nil && s.language() != "go":
		err = s.extract(p.Served)
	case s.language() == "go":
		if doc, docErr := readCommittedContract(origin, s.metadata.Identity); docErr != nil {
			return nil, docErr
		} else if doc != nil {
			s.metadata = doc.Metadata
		}
	}
	if err == nil && snapshot {
		_, err = SnapshotSource(origin, origin, "")
	}
	return s, err
}

func Prepare(ctx context.Context, consumers []Consumer, options Options) (*Prepared, error) {
	return prepare(ctx, consumers, options, false)
}

type fetch struct {
	document *Document
	err      error
}

// preparer holds what preparation shares between consumers: each path source extracted once, each
// registry and endpoint source fetched once, and the consumers whose documents are being made.
type preparer struct {
	*Prepared
	paths    map[string]*preparedSource
	fetched  map[string]*fetch
	visiting map[*preparedConsumer]bool
}

func prepare(ctx context.Context, consumers []Consumer, options Options, snapshot bool) (*Prepared, error) {
	o := options.defaults()
	p := &preparer{
		Prepared: &Prepared{consumers: make([]*preparedConsumer, 0, len(consumers)), documents: map[string]*Document{}},
		paths:    map[string]*preparedSource{}, fetched: map[string]*fetch{}, visiting: map[*preparedConsumer]bool{},
	}
	ctx, cancel := context.WithCancel(ctx)
	var group sync.WaitGroup
	defer group.Wait()
	defer cancel()
	var paths []*preparedSource
	for _, c := range consumers {
		for _, source := range append([]Source{{Server: c.Server}}, c.Sources...) {
			switch server := source.Server.(type) {
			case Path:
				if _, done := p.paths[server.Dir]; server.Dir == "" || done {
					continue
				}
				s, err := prepareSource(server, snapshot)
				if err != nil {
					return nil, err
				}
				p.paths[server.Dir], paths = s, append(paths, s)
			case Registry, Endpoint, Installed:
				if _, started := p.fetched[source.key()]; !started {
					result := &fetch{}
					p.fetched[source.key()] = result
					group.Go(func() { result.document, result.err = ResolveDocument(ctx, source, o) })
				}
			}
		}
		p.consumers = append(p.consumers, &preparedConsumer{Consumer: c, server: p.paths[c.Server.Dir], packages: map[string]map[string][]byte{}})
	}
	if err := extractSources(ctx, paths, o, true); err != nil {
		return nil, err
	}
	group.Wait()
	for _, c := range p.consumers {
		if err := p.prepareConsumer(ctx, c); err != nil {
			return nil, err
		}
	}
	return p.Prepared, nil
}

func (p *preparer) resolve(ctx context.Context, source Source) (*Document, error) {
	switch server := source.Server.(type) {
	case Path:
		dep := p.paths[server.Dir]
		if i := slices.IndexFunc(p.consumers, func(c *preparedConsumer) bool { return c.server != nil && c.server.origin == dep.origin }); i >= 0 {
			err := p.prepareConsumer(ctx, p.consumers[i])
			return p.consumers[i].document, err
		}
		return NewDocument(dep.metadata)
	case Registry, Endpoint, Installed:
		fetched := p.fetched[source.key()]
		if fetched.err != nil {
			return nil, fmt.Errorf("%s: %w", source.Server, fetched.err)
		}
		return fetched.document, nil
	}
	return ResolveDocument(ctx, source, Options{})
}

func (p *preparer) prepareConsumer(ctx context.Context, c *preparedConsumer) error {
	if c.document != nil {
		return nil
	}
	if p.visiting[c] {
		return fmt.Errorf("contract dependency cycle at %s", c.Name)
	}
	p.visiting[c] = true
	identity := Identity{Name: c.Name, Version: unversioned}
	var schema *Contract
	if c.server != nil {
		if !lexicallyInside(c.server.origin, c.Dir) {
			return fmt.Errorf("%s: own server %s is outside %s", c.Name, c.server.origin, c.Dir)
		}
		identity, schema = c.server.metadata.Identity, c.server.metadata.Schema
	} else if d, err := Descriptor(c.Dir); err != nil {
		return err
	} else if d != nil {
		identity = Identity{Name: d.Name, Version: d.Version}
	} else if m, err := manifestIdentity(c.Dir, c.Targets); err != nil {
		return err
	} else if m.Name != "" {
		identity = m
	}
	own := &Metadata{Identity: identity, Schema: schema, Requires: map[string]string{}}
	aliases := map[string]Server{}
	for _, source := range c.Sources {
		meta, err := p.resolve(ctx, source)
		if err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
		if meta.Schema == nil {
			return fmt.Errorf("%s: %s has no contract", c.Name, source.Server)
		}
		alias := cmp.Or(source.Alias, ServerKey(meta.Identity.Name))
		if !appName.MatchString(alias) {
			return fmt.Errorf("%s: cannot derive a client name from %q; write ALIAS=%s", c.Name, meta.Identity.Name, source.Server)
		}
		if prior, taken := aliases[alias]; taken {
			return fmt.Errorf("%s: %s and %s both become apps.%s; write ALIAS= for one of them", c.Name, prior, source.Server, alias)
		}
		aliases[alias], own.Requires[alias], p.documents[meta.Digest] = source.Server, meta.Digest, meta
	}
	document, err := NewDocument(own)
	if err != nil {
		return err
	}
	for _, target := range c.Targets {
		if c.packages[target], err = c.clients(target, own, p.documents); err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
	}
	p.documents[document.Digest], c.document = document, document
	return nil
}

func Generate(ctx context.Context, consumers []Consumer, options Options) error {
	release, err := AcquireLocks(consumers)
	if err != nil {
		return err
	}
	defer release()
	if err := MapClients(consumers, options); err != nil {
		return err
	}
	for _, c := range consumers {
		for _, target := range c.Targets {
			pkg, node := NodePackages[target]
			if node && installedRuntime(c.Dir, pkg) != nil || target == TargetPy && pythonEnvironment(c.Dir) == "" {
				_, err := Install(ctx, c.Dir, options)
				if err == nil && node {
					err = installedRuntime(c.Dir, pkg)
				}
				if err != nil {
					return fmt.Errorf("%s: %w", c.Name, err)
				}
			}
		}
	}
	prepared, err := prepare(ctx, consumers, options, true)
	if err != nil {
		return err
	}
	return prepared.Write(options.defaults().Stdout)
}

func (p *Prepared) Write(stdout io.Writer) error {
	for _, c := range p.consumers {
		if err := c.write(c.Dir); err != nil {
			return err
		}
		for _, target := range c.Targets {
			fmt.Fprintf(stdout, "%s: generated %s types\n", c.Name, target)
		}
	}
	return nil
}

func (p *Prepared) WriteClients(consumer, dir string) error {
	if c := p.consumer(consumer); c != nil {
		return c.write(dir)
	}
	return nil
}

func (c *preparedConsumer) write(dir string) error {
	for _, target := range c.Targets {
		if err := writeSlot(dir, target, c.packages[target]); err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
	}
	return nil
}

func AcquireLocks(consumers []Consumer) (func(), error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(cache, "holon", "type-locks")
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	for _, c := range consumers {
		real, err := filepath.EvalSymlinks(c.Dir)
		if err != nil {
			return nil, err
		}
		paths[real] = true
	}
	var locks []*flock.Flock
	release := func() {
		for _, lock := range locks {
			_ = lock.Unlock()
		}
	}
	for _, p := range slices.Sorted(maps.Keys(paths)) {
		lock := flock.New(filepath.Join(dir, digest.FromString(p).Encoded()+".lock"))
		ok, err := lock.TryLock()
		if err == nil && !ok {
			err = fmt.Errorf("%s is already managed by another holon command; stop it before changing dependency bindings", p)
		}
		if err != nil {
			release()
			return nil, err
		}
		locks = append(locks, lock)
	}
	return release, nil
}
