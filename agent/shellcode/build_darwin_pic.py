#!/usr/bin/env python3
"""构建 darwin x86_64 / arm64 小体积纯 PIC Stage Mach-O 可执行文件（无需 osxcross / macOS SDK）。

原理：
1. x86_64 用 NASM -f bin 输出纯位置无关平坦机器码（含 host_ph/port_ph 与尾部不可达 EXTRA_PAD）。
2. arm64 用 clang --target=arm64-apple-darwin 汇编成 Mach-O .o，纯 Python 解析其 LC_SEGMENT_64
   找到 __text 段并断言 nreloc==0（代码内仅 adr 局部寻址与局部跳转，无外部重定位），抽出纯字节。
3. 将平坦机器码封装为最小静态 Mach-O（mach_header_64 + LC_SEGMENT_64(__TEXT, R-X) + LC_MAIN，
   代码放在文件偏移 0x1000，无 LC_LOAD_DYLINKER，内核直接跳到 LC_MAIN 入口）。
4. 枚举 EXTRA_PAD 直到 8 个 host 4B 占位与端口占位 d9 03 在整个 Mach-O 中各恰好出现 1 次。
"""
import os
import struct
import subprocess


def extract_macho_text(obj_bytes: bytes) -> tuple[bytes, int, int]:
    magic, cputype, cpusubtype, _ft, ncmds = struct.unpack_from("<IIIII", obj_bytes, 0)
    if magic != 0xFEEDFACF:
        raise ValueError(f"not Mach-O 64: {magic:#x}")
    p = 32
    for _ in range(ncmds):
        cmd, csz = struct.unpack_from("<II", obj_bytes, p)
        if cmd == 0x19:  # LC_SEGMENT_64
            nsects = struct.unpack_from("<I", obj_bytes, p + 64)[0]
            s = p + 72
            for _ in range(nsects):
                sectname = obj_bytes[s:s + 16].split(b"\x00")[0]
                size = struct.unpack_from("<Q", obj_bytes, s + 40)[0]
                off, _reloff, nreloc = struct.unpack_from("<III", obj_bytes, s + 48)
                if sectname in (b"__text", b"__textcoal_nt"):
                    if nreloc != 0:
                        raise RuntimeError(f"__text has {nreloc} relocations (PIC code must have 0)")
                    return obj_bytes[off:off + size], cputype, cpusubtype
                s += 80
        p += csz
    raise RuntimeError("__text section not found in Mach-O object")


def wrap_macho(text_bytes: bytes, cputype: int, cpusubtype: int, code_off: int = 0x1000) -> bytes:
    file_size = code_off + len(text_bytes)
    vmsize = (file_size + 0x3FFF) & ~0x3FFF
    # mach_header_64 (32B)
    hdr = struct.pack("<IIIIIIII",
                      0xFEEDFACF, cputype, cpusubtype, 2,  # magic, cpu, sub, MH_EXECUTE
                      2, 72 + 24, 0x1, 0)                   # ncmds=2, sizeofcmds, MH_NOUNDEFS, reserved
    # segment_command_64 (72B): __TEXT, vmaddr=0x100000000, R-X
    seg = struct.pack("<II16sQQQQiiII",
                      0x19, 72, b"__TEXT",
                      0x100000000, vmsize, 0, file_size,
                      5, 5, 0, 0)
    # entry_point_command LC_MAIN (24B): entryoff = code_off（相对 fileoff=0 的文件偏移）
    lc_main = struct.pack("<IIQQ", 0x80000028, 24, code_off, 0)
    out = bytearray(hdr + seg + lc_main)
    out.extend(b"\x00" * (code_off - len(out)))
    out.extend(text_bytes)
    return bytes(out)


def build_darwin_pic_stages(repo_shellcode: str, out_stage_dir: str, work_dir: str):
    os.makedirs(out_stage_dir, exist_ok=True)
    os.makedirs(work_dir, exist_ok=True)
    pats = [bytes([k]) * 4 for k in (1, 9, 3, 4, 5, 6, 7, 8)]
    port = b"\xd9\x03"

    for mode in ("tcp", "ws"):
        for arch in ("amd64", "arm64"):
            found = False
            for pad in range(256):
                if arch == "amd64":
                    cmd = ["nasm", "-f", "bin", "-DPLAT=d64", "-DEXTRA_PAD=" + str(pad)]
                    if mode == "ws":
                        cmd.append("-DWS")
                    tmp_bin = os.path.join(work_dir, f"d64_{mode}_{pad}.bin")
                    cmd += ["-o", tmp_bin, os.path.join(repo_shellcode, "stage_darwin_x64.asm")]
                    subprocess.run(cmd, check=True)
                    code = open(tmp_bin, "rb").read()
                    text = code
                    cpu, sub = 0x01000007, 3
                else:
                    sdir = work_dir
                    os.makedirs(sdir, exist_ok=True)
                    obj = os.path.join(sdir, f"darwin_arm64_{mode}_{pad}.o")
                    cmd = ["clang", "--target=arm64-apple-darwin", "-x", "assembler-with-cpp"]
                    if mode == "ws":
                        cmd.append("-DWS")
                    cmd += ["-DEXTRA_PAD=" + str(pad), "-c",
                            os.path.join(repo_shellcode, "stage_darwin_arm64.s"), "-o", obj]
                    subprocess.run(cmd, check=True)
                    text, cpu, sub = extract_macho_text(open(obj, "rb").read())

                macho = wrap_macho(text, cpu, sub)
                if all(macho.count(p) == 1 for p in pats) and macho.count(port) == 1:
                    out_p = os.path.join(out_stage_dir, f"{mode}_darwin_{arch}")
                    with open(out_p, "wb") as f:
                        f.write(macho)
                    os.chmod(out_p, 0o755)
                    print(f"[stage-darwin-pic] OK {mode}_darwin_{arch} pad={pad} "
                          f"code={len(text)}B macho={len(macho)}B placeholders=1 each")
                    found = True
                    break
            if not found:
                raise RuntimeError(f"failed to find non-colliding darwin PIC pad for {mode}_{arch}")
