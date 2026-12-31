"""Verify generator installs from a local Go proxy with no live checksum service."""
import argparse
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import zipfile

parser = argparse.ArgumentParser()
parser.add_argument('--go', required=True)
parser.add_argument('--proxy', type=Path, required=True, help='tools/go-proxy or a Go cache/download directory')
args = parser.parse_args()
go = str(Path(args.go).resolve())
modules = Path(__file__).resolve().parents[1] / 'tools' / 'generators'

with tempfile.TemporaryDirectory(prefix='generator-check-') as tmp:
    root = Path(tmp)
    env = dict(os.environ, GOENV='off', GOWORK='off', GOTOOLCHAIN='local',
               GOPROXY=args.proxy.resolve().as_uri(), GOSUMDB='sum.golang.org http://127.0.0.1:1',
               GOMODCACHE=str(root / 'modules'), GOBIN=str(root / 'bin'),
               GOPRIVATE='', GONOPROXY='', GONOSUMDB='', GOFLAGS='-modcacherw', CGO_ENABLED='0')
    for name in ('GOOS', 'GOARCH'):
        env.pop(name, None)

    def install(name, package):
        return subprocess.run([go, 'install', '-mod=readonly', '-buildvcs=false', package],
                              cwd=modules / name, env=env, text=True,
                              stdout=subprocess.PIPE, stderr=subprocess.STDOUT)

    protobuf = 'google.golang.org/protobuf/cmd/protoc-gen-go'
    for name, package in [('protobuf', protobuf), ('protorpc', 'github.com/chai2010/protorpc/protoc-gen-protorpc')]:
        result = install(name, package)
        assert result.returncode == 0, result.stdout
        print('PASS offline install', name)

    # Corrupt only a private copy and repeat with a second empty cache.
    module = 'google.golang.org/protobuf'
    version = (modules / 'protobuf' / 'go.mod').read_text().split('require ' + module + ' ')[1].split()[0]
    target = root / 'proxy' / module / '@v'
    target.mkdir(parents=True)
    for suffix in ('.info', '.mod', '.zip'):
        shutil.copyfile(args.proxy / module / '@v' / (version + suffix), target / (version + suffix))
    with zipfile.ZipFile(target / (version + '.zip'), 'a') as archive:
        archive.writestr(module + '@' + version + '/unexpected.txt', 'modified')
    env.update(GOPROXY=(root / 'proxy').as_uri(), GOMODCACHE=str(root / 'fresh'))
    result = install('protobuf', protobuf)
    assert result.returncode != 0 and 'checksum mismatch' in result.stdout, result.stdout
    print('PASS modified module rejected')
