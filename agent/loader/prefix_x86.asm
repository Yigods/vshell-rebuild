; x86 RDI loader 前置桩：入口 ecx = image base
; 调用 cdecl C 函数 _loader_main(img, LoadLibraryA, GetProcAddress)
BITS 32

section .text
global _loader_entry_point
extern _loader_main

_loader_entry_point:
    push ebp
    mov ebp, esp
    push ebx
    push esi
    push edi
    sub esp, 0x20               ; 局部槽位 [esp+0 .. esp+28]

    mov edi, ecx                ; edi = img（整个函数不再写 edi，pushad 亦保留）

    ; ---- 遍历已加载模块：第一个导出 LoadLibraryA 的模块即 kernel32 ----
    mov eax, [fs:0x30]
    mov eax, [eax+0x0c]
    mov esi, [eax+0x14]         ; InMemoryOrderModuleList 第一个 Flink
.kw:
    mov eax, [esi+0x10]         ; 候选 DllBase
    test eax, eax
    jz .kn
    mov [esp+4], esi            ; 保存当前 Flink
    mov [esp+8], eax            ; 保存候选 DllBase
    mov ebx, eax                ; ebx = 候选模块基址

    ; 计算字符串 PIC 地址：call/pop 基址
    call .anchor1
.anchor1:
    pop edx
    lea esi, [edx + (s_LoadLibraryA - .anchor1)]
    call resolve_export32
    test eax, eax
    jnz .kfound
    mov esi, [esp+4]
.kn:
    mov esi, [esi]
    jmp .kw

.kfound:
    mov ebx, [esp+8]            ; ebx = kernel32 DllBase
    mov [esp+12], eax           ; [esp+12] = LoadLibraryA（上一步解析结果）

    call .anchor2
.anchor2:
    pop edx
    lea esi, [edx + (s_GetProcAddress - .anchor2)]
    call resolve_export32
    test eax, eax
    jz .fail
    mov edx, [esp+12]           ; edx = LoadLibraryA（eax = GetProcAddress）

    push eax                    ; arg3 = GetProcAddress（cdecl 右到左压栈）
    push edx                    ; arg2 = LoadLibraryA
    push edi                    ; arg1 = img
    call _loader_main
    add esp, 12
    jmp .done

.fail:
    xor eax, eax
.done:
    add esp, 0x20
    pop edi
    pop esi
    pop ebx
    pop ebp
    ret

; resolve_export32: ebx = 模块基址, esi = 函数名 → eax = 地址（pushad/popad 保留所有寄存器）
resolve_export32:
    push ebp
    mov ebp, esp
    pushad
    sub esp, 0x20

    mov eax, [ebx+0x3c]
    mov ecx, [ebx+eax+0x78]
    test ecx, ecx
    jz .fail
    add ecx, ebx
    mov edx, [ecx+0x18]         ; NumberOfNames
    mov [esp+0], edx
    mov edx, [ecx+0x20]         ; AddressOfNames RVA
    add edx, ebx
    mov [esp+4], edx
    mov edx, [ecx+0x24]         ; AddressOfNameOrdinals RVA
    add edx, ebx
    mov [esp+8], edx
    mov edx, [ecx+0x1c]         ; AddressOfFunctions RVA
    add edx, ebx
    mov [esp+12], edx

    mov dword [esp+16], 0       ; i = 0（索引放内存，寄存器全部留给字节比较）
.loop:
    mov edx, [esp+16]
    cmp edx, [esp+0]
    jae .fail
    mov ecx, [esp+4]
    mov eax, [ecx + edx*4]      ; name RVA
    add eax, ebx                ; eax = 当前导出名地址
    mov ecx, esi                ; ecx = 目标名地址
.cmp:
    mov dl, [eax]               ; dl 作临时字节（外层索引在内存，不依赖 edx）
    cmp dl, [ecx]
    jne .next
    test dl, dl
    jz .found
    inc eax
    inc ecx
    jmp .cmp
.next:
    inc dword [esp+16]
    jmp .loop

.found:
    mov edx, [esp+16]
    mov ecx, [esp+8]
    movzx edx, word [ecx + edx*2]
    mov ecx, [esp+12]
    mov eax, [ecx + edx*4]
    add eax, ebx
    jmp .ret
.fail:
    xor eax, eax
.ret:
    add esp, 0x20
    mov [esp+28], eax           ; 写回 pushad 块中的 EAX 槽位（esp+28 为 EAX）
    popad
    pop ebp
    ret

s_LoadLibraryA:   db "LoadLibraryA", 0
s_GetProcAddress: db "GetProcAddress", 0
