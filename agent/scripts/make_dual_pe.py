#!/usr/bin/env python3
"""将普通 PE EXE 重排并封装为“双模式反射加载 PE”（与 VShell 原版 shellcode/*.exe 机制一致，纯自有实现）。

原理：
1. 将每个节的数据移动到 RVA == PointerToRawData 的位置，设置 FileAlignment = SectionAlignment，
   SizeOfRawData 按对齐补齐，因此文件字节布局与内存映像布局一致（可原地反射映射，无需二次拷贝节）。
2. 在 PE 镜像 SizeOfImage 之后附加自研位置无关 RDI 加载器二进制（不在 PE 节内，不影响正常系统加载器加载）。
3. 重写 DOS 头前 25 字节（保留 0..1 的 MZ、e_lfanew@0x3c、0x20 状态字节均不动）：
   - x64：MZ + nop nop + call $+5; pop rcx; sub rcx,9; mov rax,rcx; add rax,SizeOfImage; call rax
   - x86：MZ + nop nop + call $+5; pop eax; sub eax,9; mov ecx,eax; lea edx,[eax+SizeOfImage]; call edx
   被内存调用（call 缓冲区首地址）时：执行 DOS 桩 → 跳到 SizeOfImage 处 RDI 加载器 → 原地重定位/导入/TLS/SEH → 调 PE 入口。
   双击/系统 CreateProcess 运行时：走正常 Windows PE 加载器从磁盘加载（FileOff==RVA 满足 PE 规范）→ 调正常入口。
"""
import argparse
import struct

STATE_OFFSET = 0x20


def u16(b, o):
    return struct.unpack_from("<H", b, o)[0]


def u32(b, o):
    return struct.unpack_from("<I", b, o)[0]


def p16(b, o, v):
    struct.pack_into("<H", b, o, v)


def p32(b, o, v):
    struct.pack_into("<I", b, o, v)


def align_up(v, a):
    if a <= 0:
        return v
    return (v + a - 1) // a * a


def make_stub(machine, size_of_image):
    if machine == 0x8664:
        # 长度 25 字节（索引 0..24），不触碰 0x20 状态字节
        s = bytearray(b"\x4d\x5a" + b"\x90\x90" + b"\xe8\x00\x00\x00\x00" + b"\x59" +
                      b"\x48\x83\xe9\x09" + b"\x48\x8b\xc1" + b"\x48\x05\x00\x00\x00\x00" + b"\xff\xd0")
        struct.pack_into("<I", s, 19, size_of_image)
        return bytes(s)
    if machine == 0x14c:
        # 长度 25 字节：ecx = base 传给 loader_entry_point；edx = base+SizeOfImage；call edx
        s = bytearray(b"\x4d\x5a" + b"\x90\x90" + b"\xe8\x00\x00\x00\x00" + b"\x58" +
                      b"\x2d\x09\x00\x00\x00" + b"\x89\xc1" + b"\x8d\x90\x00\x00\x00\x00" + b"\xff\xd2")
        struct.pack_into("<I", s, 19, size_of_image)
        return bytes(s)
    raise ValueError(f"unsupported PE machine: {machine:#x}")


def convert(input_pe: bytes, loader: bytes) -> bytes:
    if len(input_pe) < 0x400 or input_pe[:2] != b"MZ":
        raise ValueError("not a PE (bad MZ)")
    pe_off = u32(input_pe, 0x3c)
    if input_pe[pe_off:pe_off + 4] != b"PE\x00\x00":
        raise ValueError("not a PE (bad PE signature)")
    machine, nsec, _ts, _sym, _nsym, opt_sz, _chars = struct.unpack_from("<HHIIIHH", input_pe, pe_off + 4)
    if machine not in (0x8664, 0x14c):
        raise ValueError(f"unsupported machine {machine:#x}")
    opt = pe_off + 24
    magic = u16(input_pe, opt)
    if magic not in (0x20b, 0x10b):
        raise ValueError(f"unsupported optional header magic {magic:#x}")

    sec_align = u32(input_pe, opt + 32)
    file_align = sec_align  # FileAlignment == SectionAlignment → PointerToRawData == RVA 合法
    orig_size_img = u32(input_pe, opt + 56)
    orig_hdr_sz = u32(input_pe, opt + 60)
    sec_tbl = opt + opt_sz
    if sec_tbl + nsec * 40 > orig_hdr_sz:
        raise ValueError("section table exceeds SizeOfHeaders")
    new_hdr_sz = align_up(orig_hdr_sz, file_align)
    if nsec > 0:
        first_rva = min(u32(input_pe, sec_tbl + i * 40 + 12) for i in range(nsec))
        if new_hdr_sz > first_rva:
            # 保留原始 SizeOfHeaders 也能加载（原版就是 0x400），但优先紧凑对齐
            new_hdr_sz = orig_hdr_sz

    secs = []
    for i in range(nsec):
        sh = sec_tbl + i * 40
        vsize = u32(input_pe, sh + 8)
        rva = u32(input_pe, sh + 12)
        rsize = u32(input_pe, sh + 16)
        raw_off = u32(input_pe, sh + 20)
        new_rsize = align_up(max(vsize, rsize), file_align)
        secs.append((sh, rva, vsize, rsize, raw_off, new_rsize))

    calc_size_img = align_up(max(rva + max(vsize, new_rsize) for _, rva, vsize, _, _, new_rsize in secs), sec_align)
    new_size_img = max(orig_size_img, calc_size_img)
    if new_hdr_sz > new_size_img:
        raise ValueError("SizeOfHeaders exceeds SizeOfImage")

    out = bytearray(new_size_img)
    out[:orig_hdr_sz] = input_pe[:orig_hdr_sz]

    # 写 OptionalHeader 对齐/大小/Checksum
    p32(out, opt + 36, file_align)        # FileAlignment
    p32(out, opt + 56, new_size_img)      # SizeOfImage
    p32(out, opt + 60, new_hdr_sz)        # SizeOfHeaders
    p32(out, opt + 64, 0)                 # CheckSum 置 0（EXE 非必需）

    for sh, rva, vsize, rsize, raw_off, new_rsize in secs:
        p32(out, sh + 16, new_rsize)      # SizeOfRawData
        p32(out, sh + 20, rva)            # PointerToRawData == VirtualAddress
        if raw_off >= len(input_pe) or rsize == 0:
            continue
        avail = min(rsize, len(input_pe) - raw_off, new_rsize)
        out[rva:rva + avail] = input_pe[raw_off:raw_off + avail]

    # 清零 DOS 保留区并写入自研 bootstrap（保留 0..1 MZ、0x3c e_lfanew、0x20 状态字节）
    for i in range(2, 0x3c):
        out[i] = 0
    out[0x20] = 0
    stub = make_stub(machine, new_size_img)
    assert len(stub) <= STATE_OFFSET
    out[:len(stub)] = stub

    # 在 SizeOfImage 之后附加 RDI 加载器（按 0x1000 对齐补齐文件尾部，不影响加载）
    total = align_up(new_size_img + len(loader), 0x1000)
    out.extend(b"\x00" * (total - len(out)))
    out[new_size_img:new_size_img + len(loader)] = loader
    return bytes(out)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("input", help="输入普通 PE EXE")
    ap.add_argument("loader", help="自研 PIC RDI 加载器二进制（rdi_loader_windows_*.bin）")
    ap.add_argument("output", help="输出双模式 exe")
    args = ap.parse_args()
    with open(args.input, "rb") as f:
        src = f.read()
    with open(args.loader, "rb") as f:
        ld = f.read()
    res = convert(src, ld)
    with open(args.output, "wb") as f:
        f.write(res)
    print(f"dual PE: {args.input} ({len(src)}B) + loader ({len(ld)}B) -> {args.output} ({len(res)}B)")


if __name__ == "__main__":
    main()
