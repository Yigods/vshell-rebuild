/*
 * 自研 eBPF XDP 正向载荷敲门/放行程序（零系统头依赖，clang -target bpfel 编译）。
 * 纯字节偏移解析 IPv4/TCP 头，避免位域字节序差异，验证器边界检查明确。
 */
#define SEC(name) __attribute__((section(name), used))

#define BPF_MAP_TYPE_HASH 1
#define BPF_MAP_TYPE_ARRAY 2

struct xdp_md {
    unsigned int data;
    unsigned int data_end;
};
struct __sk_buff;

struct bpf_map_def {
    unsigned int type;
    unsigned int key_size;
    unsigned int value_size;
    unsigned int max_entries;
    unsigned int map_flags;
};

SEC("maps") struct bpf_map_def knock_map = {
    BPF_MAP_TYPE_HASH, 4, 4, 1024, 0,
};
SEC("maps") struct bpf_map_def forward_map = {
    BPF_MAP_TYPE_HASH, 4, 4, 1024, 0,
};
SEC("maps") struct bpf_map_def cfg_map = {
    BPF_MAP_TYPE_ARRAY, 4, 4, 4, 0,
};

static void *(*bpf_map_lookup_elem)(void *map, const void *key) = (void *)1;
static long (*bpf_map_update_elem)(void *map, const void *key, const void *value, unsigned long long flags) = (void *)2;

#define ETH_P_IP_V 0x0800
#define IPPROTO_TCP_V 6
#define XDP_ABORTED 0
#define XDP_DROP 1
#define XDP_PASS 2

SEC("xdp")
int xdp_ingress(struct xdp_md *ctx) {
    unsigned char *data = (unsigned char *)(long)ctx->data;
    unsigned char *data_end = (unsigned char *)(long)ctx->data_end;
    if (data + 14 > data_end) return XDP_PASS;
    unsigned int eth_type = ((unsigned int)data[12] << 8) | data[13];
    if (eth_type != ETH_P_IP_V) return XDP_PASS;

    unsigned char *ip = data + 14;
    if (ip + 20 > data_end) return XDP_PASS;
    unsigned int ihl = (ip[0] & 0x0f) * 4;
    if (ihl < 20 || ip + ihl + 20 > data_end) return XDP_PASS;
    if (ip[9] != IPPROTO_TCP_V) return XDP_PASS;
    if ((ip[12] == 0 && ip[13] == 0 && ip[14] == 0 && ip[15] == 0)) return XDP_PASS;

    unsigned char *tcp = ip + ihl;
    unsigned int dport = ((unsigned int)tcp[2] << 8) | tcp[3];
    unsigned int sport = ((unsigned int)tcp[0] << 8) | tcp[1];

    unsigned int zero = 0;
    unsigned int *pp = (unsigned int *)bpf_map_lookup_elem(&cfg_map, &zero);
    if (pp && *pp != 0 && dport != *pp) return XDP_PASS;

    unsigned int doff = (tcp[12] >> 4) * 4;
    if (doff < 20 || tcp + doff > data_end) return XDP_PASS;
    unsigned int tot_len = ((unsigned int)ip[2] << 8) | ip[3];
    if (tot_len < ihl + doff + 5) return XDP_PASS;
    unsigned char *payload = tcp + doff;
    if (payload + 5 > data_end) return XDP_PASS;

    /* 严格匹配段首 5 字节敲门魔数：记录状态后 XDP_DROP，避免探测字节进入用户 socket */
    if (payload[0] == 0x66 && payload[1] == 0x32 &&
        payload[2] == 0x87 && payload[3] == 0x88 &&
        payload[4] == 0x99) {
        unsigned int key = 0;
        __builtin_memcpy(&key, ip + 12, 4);
        unsigned int one = 1;
        bpf_map_update_elem(&knock_map, &key, &one, 0);
        return XDP_DROP;
    }

    unsigned int flags = tcp[13];
    if ((flags & 0x02) && !(flags & 0x10)) {
        unsigned int skey = 0;
        __builtin_memcpy(&skey, ip + 12, 4);
        unsigned int *st = (unsigned int *)bpf_map_lookup_elem(&knock_map, &skey);
        if (!st) return XDP_PASS;
        if (*st == 1) {
            unsigned int two = 2;
            bpf_map_update_elem(&knock_map, &skey, &two, 0);
            bpf_map_update_elem(&forward_map, &skey, &sport, 0);
            return XDP_DROP;
        } else if (*st == 2) {
            unsigned int *spp = (unsigned int *)bpf_map_lookup_elem(&forward_map, &skey);
            if (spp && *spp == sport) return XDP_DROP;
            unsigned int three = 3;
            bpf_map_update_elem(&knock_map, &skey, &three, 0);
            return XDP_PASS;
        }
        return XDP_PASS;
    }
    return XDP_PASS;
}

SEC("tc")
int tc_egress(struct __sk_buff *skb) {
    return 0; /* TC_ACT_OK */
}

SEC("license") char _license[] = "GPL";
