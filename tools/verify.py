import re
import sys
from pathlib import Path

from google.protobuf import descriptor_pb2, descriptor_pool

SCALARS = {
    "double": 1, "float": 2, "int64": 3, "uint64": 4, "int32": 5, "fixed64": 6,
    "fixed32": 7, "bool": 8, "string": 9, "bytes": 12, "uint32": 13,
    "sfixed32": 15, "sfixed64": 16, "sint32": 17, "sint64": 18,
}
TOKEN = re.compile(r'"[^"]*"|//[^\n]*|[A-Za-z_.][A-Za-z0-9_.]*|-?\d+|[{}()<>=;,]')


def tokens(text):
    return [t for t in TOKEN.findall(text) if not t.startswith("//")]


class Parser:
    def __init__(self, toks):
        self.t = toks
        self.i = 0

    def peek(self):
        return self.t[self.i]

    def next(self):
        v = self.t[self.i]
        self.i += 1
        return v

    def expect(self, v):
        got = self.next()
        if got != v:
            raise SyntaxError(f"expected {v!r} got {got!r} at token {self.i}")


def parse_file(path, rel):
    p = Parser(tokens(path.read_text()))
    fd = descriptor_pb2.FileDescriptorProto()
    fd.name = rel
    while p.i < len(p.t):
        kw = p.next()
        if kw == "syntax":
            p.expect("=")
            fd.syntax = p.next().strip('"')
            p.expect(";")
        elif kw == "package":
            fd.package = p.next()
            p.expect(";")
        elif kw == "import":
            fd.dependency.append(p.next().strip('"'))
            p.expect(";")
        elif kw == "option":
            name = p.next()
            p.expect("=")
            val = p.next()
            p.expect(";")
            if name == "go_package":
                fd.options.go_package = val.strip('"')
        elif kw == "message":
            parse_message(p, fd.message_type.add(), fd)
        elif kw == "service":
            parse_service(p, fd.service.add())
        else:
            raise SyntaxError(f"unexpected {kw!r} in {rel}")
    return fd


def set_type(field, tname):
    if tname in SCALARS:
        field.type = SCALARS[tname]
    else:
        field.type = descriptor_pb2.FieldDescriptorProto.TYPE_MESSAGE
        field.type_name = tname


def parse_message(p, msg, fd):
    msg.name = p.next()
    p.expect("{")
    proto3 = fd.syntax == "proto3"
    optional_index = 0
    while p.peek() != "}":
        kw = p.next()
        if kw == "enum":
            e = msg.enum_type.add()
            e.name = p.next()
            p.expect("{")
            while p.peek() != "}":
                n = p.next()
                if n == "option":
                    p.next(); p.expect("="); v = p.next(); p.expect(";")
                    e.options.allow_alias = v == "true"
                    continue
                p.expect("=")
                v = int(p.next())
                p.expect(";")
                val = e.value.add()
                val.name = n
                val.number = v
            p.expect("}")
            continue
        f = msg.field.add()
        L = descriptor_pb2.FieldDescriptorProto
        f.label = L.LABEL_OPTIONAL
        if kw == "map":
            p.expect("<")
            k = p.next()
            p.expect(",")
            v = p.next()
            p.expect(">")
            name = p.next()
            p.expect("=")
            num = int(p.next())
            p.expect(";")
            entry = msg.nested_type.add()
            entry.name = "".join(w.capitalize() for w in name.split("_")) + "Entry"
            entry.options.map_entry = True
            kf = entry.field.add()
            kf.name, kf.number, kf.label = "key", 1, L.LABEL_OPTIONAL
            set_type(kf, k)
            vf = entry.field.add()
            vf.name, vf.number, vf.label = "value", 2, L.LABEL_OPTIONAL
            set_type(vf, v)
            f.name, f.number, f.label = name, num, L.LABEL_REPEATED
            f.type = L.TYPE_MESSAGE
            f.type_name = f".{fd.package}.{msg.name}.{entry.name}"
            continue
        label = None
        if kw in ("repeated", "optional"):
            label = kw
            kw = p.next()
        name = p.next()
        p.expect("=")
        num = int(p.next())
        p.expect(";")
        f.name, f.number = name, num
        set_type(f, kw)
        if label == "repeated":
            f.label = L.LABEL_REPEATED
        elif label == "optional" and proto3:
            f.proto3_optional = True
            od = msg.oneof_decl.add()
            od.name = f"_{name}"
            f.oneof_index = len(msg.oneof_decl) - 1
    p.expect("}")


def parse_service(p, svc):
    svc.name = p.next()
    p.expect("{")
    while p.peek() != "}":
        p.expect("rpc")
        m = svc.method.add()
        m.name = p.next()
        p.expect("(")
        if p.peek() == "stream":
            p.next()
            m.client_streaming = True
        m.input_type = p.next()
        p.expect(")")
        p.expect("returns")
        p.expect("(")
        if p.peek() == "stream":
            p.next()
            m.server_streaming = True
        m.output_type = p.next()
        p.expect(")")
        p.expect(";")
    p.expect("}")


def qualify(fd, files_by_pkg_types):
    pkg = fd.package

    def fix(tname):
        if tname.startswith("."):
            return tname
        return f".{pkg}.{tname}" if tname.count(".") == 0 else f".{tname}"

    def walk(msg):
        for f in msg.field:
            if f.type_name and not f.type_name.startswith("."):
                f.type_name = fix(f.type_name)
        for n in msg.nested_type:
            walk(n)

    for m in fd.message_type:
        walk(m)
    for s in fd.service:
        for m in s.method:
            m.input_type = fix(m.input_type)
            m.output_type = fix(m.output_type)


def main(root):
    root = Path(root)
    files = {}
    for path in sorted(root.rglob("*.proto")):
        rel = str(path.relative_to(root))
        files[rel] = parse_file(path, rel)
    for fd in files.values():
        qualify(fd, None)
    pool = descriptor_pool.DescriptorPool()
    from google.protobuf import wrappers_pb2
    wf = descriptor_pb2.FileDescriptorProto()
    wrappers_pb2.DESCRIPTOR.CopyToProto(wf)
    pool.Add(wf)
    added = set(["google/protobuf/wrappers.proto"])
    pending = dict(files)
    progress = True
    while pending and progress:
        progress = False
        for rel, fd in list(pending.items()):
            if all(d in added for d in fd.dependency):
                pool.Add(fd)
                added.add(rel)
                del pending[rel]
                progress = True
    if pending:
        print("UNRESOLVED / CYCLIC:", {r: [d for d in fd.dependency if d not in added] for r, fd in pending.items()})
        sys.exit(1)
    n_msg = sum(len(fd.message_type) for fd in files.values())
    n_rpc = sum(len(m.method) for fd in files.values() for m in fd.service)
    summary = f"OK: {len(files)} files, {n_msg} top-level messages, {n_rpc} rpcs, no cycles, all types resolve"
    return pool, summary


if __name__ == "__main__":
    print(main(sys.argv[1])[1])
