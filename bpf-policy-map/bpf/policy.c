//go:build ignore

#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_endian.h>

char __license[] SEC("license") = "Dual MIT/GPL";

#ifndef NULL
# define NULL ((void *)0)
#endif
#ifndef TC_ACT_OK
# define TC_ACT_OK   0
#endif
#ifndef TC_ACT_SHOT
# define TC_ACT_SHOT 2
#endif

#define ETH_P_IP 0x0800

#define DIR_INGRESS 0

#define IDENTITY_UNKNOWN    0
#define IDENTITY_WORLD      2
#define IDENTITY_AGG_WORLD  13
#define IDENTITY_MIN_ALLOC  100

#define STATIC_PREFIX_BITS 40
#define PROTO_PREFIX_BITS  8
#define FULL_PREFIX_BITS   (STATIC_PREFIX_BITS + PROTO_PREFIX_BITS + 16)

#define PRECEDENCE_MAX 0xFFFFFFFFu

#define ST_SEEN        0
#define ST_ALLOW_SPEC  1
#define ST_ALLOW_AGG   2
#define ST_DENY        3
#define ST_NO_POLICY   4
#define ST_SLOTS       5

struct policy_key {
  __u32 prefixlen;
  __u32 identity;
  __u8 dir;
  __u8 protocol;
  __be16 dport;
};

struct policy_entry {
  __u8 deny;
  __u8 lpm_prefix_length;
  __u16 pad;
  __u32 precedence;
};

struct verdict_event {
  __be32 saddr;
  __u32 identity;
  __u32 matched_prefixlen;
  __be16 dport;
  __u8 protocol;
  __u8 verdict;
  __u8 via_agg;
  __u8 pad[3];
};

struct {
  __uint(type, BPF_MAP_TYPE_HASH);
  __type(key, __be32);
  __type(value, __u32);
  __uint(pinning, LIBBPF_PIN_BY_NAME);
  __uint(max_entries, 4096);
} ipcache SEC(".maps");

struct {
  __uint(type, BPF_MAP_TYPE_LPM_TRIE);
  __type(key, struct policy_key);
  __type(value, struct policy_entry);
  __uint(pinning, LIBBPF_PIN_BY_NAME);
  __uint(max_entries, 16384);
  __uint(map_flags, BPF_F_NO_PREALLOC);
} policy SEC(".maps");

struct {
  __uint(type, BPF_MAP_TYPE_ARRAY);
  __type(key, __u32);
  __type(value, __u64);
  __uint(pinning, LIBBPF_PIN_BY_NAME);
  __uint(max_entries, ST_SLOTS);
} stats SEC(".maps");

struct {
  __uint(type, BPF_MAP_TYPE_RINGBUF);
  __uint(max_entries, 1 << 16);
  __type(value, struct verdict_event);
} events SEC(".maps");

static __always_inline void bump(__u32 idx) {
  __u64 *v = bpf_map_lookup_elem(&stats, &idx);

  if (v) __sync_fetch_and_add(v, 1);
}

static __always_inline __u32 aggregate_for(__u32 id) {
  if (id == IDENTITY_UNKNOWN || id == IDENTITY_AGG_WORLD) return id;
  if (id < IDENTITY_MIN_ALLOC) return IDENTITY_UNKNOWN;
  return IDENTITY_AGG_WORLD;
}

struct tuple {
  __be32 saddr;
  __be16 dport;
  __u8 protocol;
};

static __always_inline int parse_tuple(struct __sk_buff *skb, struct tuple *t) {
  void *data = (void *)(long)skb->data;
  void *data_end = (void *)(long)skb->data_end;

  struct ethhdr *eth = data;
  if ((void *)(eth + 1) > data_end) return -1;

  // ruling out arp
  if (eth->h_proto != bpf_htons(ETH_P_IP)) return -1;

  struct iphdr *ip = (void *)(eth + 1);
  if ((void *)(ip + 1) > data_end) return -1;

  __u32 ihl = ip->ihl;
  if (ihl < 5) return -1;

  void *l4 = (void *)ip + ihl * 4;
  if (l4 > data_end) return -1;

  t->saddr = ip->saddr;
  t->protocol = ip->protocol;
  t->dport = 0;

  if (ip->protocol == IPPROTO_TCP) {
    struct tcphdr *tcp = l4;
    if ((void *)(tcp + 1) > data_end) return -1;

    t->dport = tcp->dest;
  } else if (ip->protocol == IPPROTO_UDP) {
    struct udphdr *udp = l4;
    if ((void *)(udp + 1) > data_end) return -1;

    t->dport = udp->dest;
  }

  return 0;
}

static __always_inline const struct policy_entry *
policy_lookup(__u32 identity, __u8 dir, __u8 proto, __be16 dport, __u8 *via_agg) {
  const struct policy_entry *spec = NULL, *agg = NULL;
  struct policy_key key = {};

  *via_agg = 0;

  // always full prefix for search
  key.prefixlen = FULL_PREFIX_BITS;
  key.identity = identity;
  key.dir = dir;
  key.protocol = proto;
  key.dport = dport;

  spec = bpf_map_lookup_elem(&policy, &key);

  if (spec && spec->precedence == PRECEDENCE_MAX) return spec;

  key.identity = aggregate_for(identity);
  if (key.identity != identity) agg = bpf_map_lookup_elem(&policy, &key);

  if (!spec && !agg && key.identity != IDENTITY_UNKNOWN) {
    key.identity = IDENTITY_UNKNOWN;
    agg = bpf_map_lookup_elem(&policy, &key);
  }

  if (spec && agg) {
    if (agg->precedence > spec->precedence) {
      *via_agg = 1;
      return agg;
    }

    if (spec->precedence > agg->precedence) return spec;
    if (agg->lpm_prefix_length > spec->lpm_prefix_length) {
      *via_agg = 1;
      return agg;
    }

    return spec;
  }

  if (spec) return spec;
  if (agg) {
    *via_agg = 1;
    return agg;
  }

  return NULL;
}

SEC("tc")
int policy_ingress(struct __sk_buff *skb) {
  struct tuple t;
  if (parse_tuple(skb, &t) < 0) return TC_ACT_OK;

  bump(ST_SEEN);

  __u32 identity = IDENTITY_WORLD;
  __u32 *id = bpf_map_lookup_elem(&ipcache, &t.saddr);
  if (id) identity = *id;

  __u8 via_agg = 0;
  const struct policy_entry *e =
    policy_lookup(identity, DIR_INGRESS, t.protocol, t.dport, &via_agg);

  __u8 verdict;
  __u32 matched = 0;

  if (!e) {
    verdict = 2;
    bump(ST_NO_POLICY);
  } else {
    matched = STATIC_PREFIX_BITS + e->lpm_prefix_length;
    if (e->deny) {
      verdict = 1;
      bump(ST_DENY);
    } else {
      verdict = 0;
      bump(via_agg ? ST_ALLOW_AGG : ST_ALLOW_SPEC);
    }
  }

  struct verdict_event *ev = bpf_ringbuf_reserve(&events, sizeof(*ev), 0);
  if (ev) {
    ev->saddr = t.saddr;
    ev->identity = identity;
    ev->matched_prefixlen = matched;
    ev->dport = t.dport;
    ev->protocol = t.protocol;
    ev->verdict = verdict;
    ev->via_agg = via_agg;
    ev->pad[0] = 0; ev->pad[1] = 0; ev->pad[2] = 0;

    bpf_ringbuf_submit(ev, 0);
  }

  return verdict == 0 ? TC_ACT_OK : TC_ACT_SHOT;
}
