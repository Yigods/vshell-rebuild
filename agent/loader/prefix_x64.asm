; x64 RDI loader 前置桩：入口 rcx = image base（由 DOS 头桩传入）
; 调用 C 函数 loader_main(img, LoadLibraryA, GetProcAddress)，Win64 ABI：rcx, rdx, r8
BITS 64
default rel

section .text
global loader_entry_point
extern loader_main

loader_entry_point:
    push rbp
    mov rbp, rsp
    push rbx
    push r12
    push r13
    push r14
    push r15
    and rsp, -16
    sub rsp, 0x40

    mov r12, rcx                ; r12 = img（callee-saved）

    ; ---- 定位 kernel32.dll（r8 = 链表头，循环内不修改 r8/r12） ----
    mov rax, [gs:0x60]
    mov rax, [rax+0x18]
    lea r8, [rax+0x20]
    mov r13, [r8]
.kw:
    cmp r13, r8
    je .fail
    mov r14, [r13+0x20]
    test r14, r14
    jz .kn
    cmp word [r13+0x48], 24
    jne .kn
    mov r15, [r13+0x50]
    lea rsi, [rel k32name]
    xor ecx, ecx
.kc:
    movzx eax, word [r15 + rcx*2]
    or eax, 0x20
    movzx edx, byte [rsi + rcx]
    cmp eax, edx
    jne .kn
    inc ecx
    cmp ecx, 12
    jb .kc
    mov rbx, r14                ; rbx = kernel32 base
    jmp .kfound
.kn:
    mov r13, [r13]
    jmp .kw

.kfound:
    lea rsi, [rel s_LoadLibraryA]
    call resolve_export
    test rax, rax
    jz .fail
    mov r13, rax                ; r13 = LoadLibraryA

    lea rsi, [rel s_GetProcAddress]
    call resolve_export
    test rax, rax
    jz .fail
    mov r14, rax                ; r14 = GetProcAddress

    mov rcx, r12                ; arg1 = img
    mov rdx, r13                ; arg2 = LoadLibraryA
    mov r8, r14                 ; arg3 = GetProcAddress
    call loader_main
    jmp .done

.fail:
    xor eax, eax
.done:
    lea rsp, [rbp-40]
    pop r15
    pop r14
    pop r13
    pop r12
    pop rbx
    pop rbp
    ret

; resolve_export: rbx = 模块基址, rsi = 函数名 → rax = 地址（保留 r12/r13）
resolve_export:
    push r12
    push r13
    mov eax, [rbx + 0x3c]
    mov r8d, [rbx + rax + 0x88]
    test r8d, r8d
    jz .fail
    add r8, rbx
    mov r9d, [r8 + 0x18]
    mov r10d, [r8 + 0x20]
    add r10, rbx
    mov r11d, [r8 + 0x24]
    add r11, rbx
    mov r12d, [r8 + 0x1c]
    add r12, rbx
    xor ecx, ecx
.name_loop:
    cmp ecx, r9d
    jae .fail
    mov eax, [r10 + rcx*4]
    lea rdi, [rbx + rax]
    xor edx, edx
.cmp:
    mov al, [rdi + rdx]
    mov r13b, [rsi + rdx]
    cmp al, r13b
    jne .next
    test al, al
    jz .found
    inc edx
    jmp .cmp
.next:
    inc ecx
    jmp .name_loop
.found:
    movzx eax, word [r11 + rcx*2]
    mov eax, [r12 + rax*4]
    add rax, rbx
    pop r13
    pop r12
    ret
.fail:
    xor eax, eax
    pop r13
    pop r12
    ret

k32name:          db "kernel32.dll", 0
s_LoadLibraryA:   db "LoadLibraryA", 0
s_GetProcAddress: db "GetProcAddress", 0
