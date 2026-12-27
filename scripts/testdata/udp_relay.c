// Standalone MSVC regression test. See third_party/patches/PATCHES.md.
#include "pb_internal.h"
#ifdef NDEBUG
#error This test requires assertions.
#endif
#include <assert.h>
#include "ProxyBridge.c"

// Exercise the actual worker on loopback without starting WinDivert.
// 4.4 zero-initializes both wildcard addresses. Change only the bind address.
static int loopback_bind(SOCKET s, const struct sockaddr *addr, int len) {
    if (addr->sa_family == AF_INET) {
        struct sockaddr_in local = *(const struct sockaddr_in *)addr;
        local.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
        return bind(s, (struct sockaddr *)&local, len);
    }
    assert(addr->sa_family == AF_INET6);
    struct sockaddr_in6 local = *(const struct sockaddr_in6 *)addr;
    local.sin6_addr = in6addr_loopback;
    return bind(s, (struct sockaddr *)&local, len);
}
#define bind loopback_bind
#include "pb_udp.c"
#include "pb_relay.c"
#undef bind

static BOOL run_udp(void) {
    relay_start_error = failed_relay_port = 0;
    running = TRUE;
    return start_relay(&udp_relay_thread, udp_relay_server, LOCAL_UDP_RELAY_PORT);
}

static void stop_udp(void) {
    running = FALSE;
    assert(WaitForSingleObject(udp_relay_thread, 5000) == WAIT_OBJECT_0);
    CloseHandle(udp_relay_thread);
    udp_relay_thread = NULL;
    assert(udp_relay_socket == INVALID_SOCKET && udp_relay_socket6 == INVALID_SOCKET);
}

static SOCKET competitor(BOOL should_bind) {
    SOCKET s = socket(AF_INET, SOCK_DGRAM, 0);
    int on = 1;
    struct sockaddr_in addr = {0};
    assert(s != INVALID_SOCKET);
    assert(setsockopt(s, SOL_SOCKET, SO_REUSEADDR, (const char*)&on, sizeof(on)) == 0);
    addr.sin_family = AF_INET;
    addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    addr.sin_port = htons(LOCAL_UDP_RELAY_PORT);
    int rc = bind(s, (struct sockaddr*)&addr, sizeof(addr));
    assert((rc == 0) == should_bind);
    return s;
}

static void check_udp(BOOL v6)
{
    const UINT16 port = 53825;
    const UINT32 ip = 0x0100007f;
    const UINT8 ip6[16] = { 0x20, 1, 0xd, 0xb8, 1 };
    const void *dst = v6 ? (const void *)ip6 : (const void *)&ip;

    sockmap_note_udp(port, v6, 101);
    assert(!udp_flow_validate(port, v6, ip, ip6, 443));
    assert(sockmap_lookup_udp(port, v6) == 101);
    assert(!sockmap_lookup_tcp(port));
    if (v6) add_connection_v6(port, TRUE, ip6, ip6, 443, 1, 101, 1);
    else add_connection(port, TRUE, ip, ip, 443, 1, 101, 1);
    cache_pid(ip, port, 101, TRUE);
    udp_direct_remember(v6, dst, port, 444);
    sockmap_note_udp(port, v6, 101);
    assert(!udp_flow_validate(port, v6, ip, ip6, 444));
    assert(udp_direct_cached(v6, dst, port, 444));
    assert(udp_flow_validate(port, v6, ip, ip6, 443));
    assert(udp_flow_get(port, v6, 1, 0, NULL, NULL, NULL));

    sockmap_note_udp(port, v6, 202);
    assert(!udp_flow_get(port, v6, 0, 1, NULL, NULL, NULL));
    assert(!udp_flow_validate(port, v6, ip, ip6, 443));
    assert(!udp_direct_cached(v6, dst, port, 444));
    assert(!get_cached_pid(ip, port, TRUE));
    assert((v6 ? get_process_id_from_udp_connection_v6(ip6, port)
               : get_process_id_from_udp_connection(ip, port)) == 202);
    assert(get_cached_pid(ip, port, FALSE) == 303);
}

static DWORD WINAPI cancel_handshake(LPVOID ready) {
    char buf;
    relay_worker_io = TRUE;
    SOCKET s = socket(AF_INET, SOCK_DGRAM, 0);
    struct sockaddr_in addr = {0};
    addr.sin_family = AF_INET;
    addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    assert(bind(s, (struct sockaddr *)&addr, sizeof(addr)) == 0);
    SetEvent((HANDLE)ready);
    assert(recv_handshake(s, &buf, 1) == SOCKET_ERROR);
    assert(WSAGetLastError() == WSA_OPERATION_ABORTED);
    closesocket(s);
    return 0;
}

static void check_cancel(void) {
    running = TRUE;
    HANDLE ready = CreateEvent(NULL, TRUE, FALSE, NULL);
    HANDLE worker = CreateThread(NULL, 0, cancel_handshake, ready, 0, NULL);
    assert(worker && WaitForSingleObject(ready, 3000) == WAIT_OBJECT_0);
    Sleep(50);
    running = FALSE;
    assert(WaitForSingleObject(worker, 1500) == WAIT_OBJECT_0);
    CloseHandle(worker);
    CloseHandle(ready);
}

static void check_routing(void) {
    dns_cache_init();
    assert(ProxyBridge_GetRelayStatus() == 0);
    assert(MAX_PROCESS_NAME >= 3 * 1024);
    assert(!match_process_list("C:\\Games\\app.exe", "app.exe"));
    assert(!match_process_list("C:\\Games\\app.exe", "D:\\Other\\app.exe"));
    port_set_direct(53000, 0);
    assert(!port_is_direct(53000) && !port_is_decided(53000));
    port_set_direct(53000, 101);
    assert(port_is_direct(53000) && port_is_decided(53000));
    port_clear(53000);
    cache_pid(0x0100007f, 53825, 303, FALSE);
    check_udp(FALSE);
    assert(!sockmap_lookup_udp(53825, TRUE));
    check_udp(TRUE);
    assert(sockmap_lookup_udp(53825, FALSE) == 202);

    // UDP port zero cannot have an owner. A TCP cache entry must not supply it.
    DWORD pid = 1;
    cache_pid(0, 0, 303, FALSE);
    assert(check_process_rule(0, 0, 0, 443, TRUE, &pid, NULL) == RULE_ACTION_DIRECT);
    assert(!pid && g_session_counts.unknown_pid == 1);
    assert(usable_action(RULE_ACTION_PROXY, 123, TRUE) == RULE_ACTION_DIRECT);
    assert(g_session_counts.proxy_fallback == 1);
    clear_pid_cache();
    assert(guard_ipv6_relay(RULE_ACTION_PROXY, RELAY_TCP6) == RULE_ACTION_BLOCK);
    assert(guard_ipv6_relay(RULE_ACTION_DIRECT, RELAY_UDP6) == RULE_ACTION_DIRECT);
    assert(g_session_counts.ipv6_block == 1);
    char path[MAX_PROCESS_NAME] = "C:\\";
    for (int i=0; i<100; ++i) strcat_s(path, sizeof(path), "中文目录\\");
    strcat_s(path, sizeof(path), "app.exe");
    assert(match_process_list("app.exe", path));
    assert(match_process_list(path, path));
    assert(!match_process_list("other.exe", path));
    LONG64 failures = g_session_counts.missing_path;
    assert(!get_process_name_from_pid(0xffffffff, path, sizeof(path)));
    assert(g_session_counts.missing_path == failures + 1);
}

int main(void) {
    WSADATA w;
    assert(WSAStartup(MAKEWORD(2, 2), &w) == 0);
    check_routing();
    check_cancel();
    SOCKET tcp6 = socket(AF_INET6, SOCK_STREAM, 0);
    if (tcp6 != INVALID_SOCKET) {
        struct sockaddr_in6 addr = {0};
        addr.sin6_family = AF_INET6;
        addr.sin6_addr = in6addr_loopback;
        addr.sin6_port = htons(LOCAL_PROXY_PORT);
        assert(bind(tcp6, (struct sockaddr *)&addr, sizeof(addr)) == 0);
        assert(listen(tcp6, 1) == 0);
        running = TRUE;
        assert(start_relay(&proxy_thread, local_proxy_server, LOCAL_PROXY_PORT));
        assert(ProxyBridge_GetRelayStatus() == RELAY_TCP4);
        assert(guard_ipv6_relay(RULE_ACTION_PROXY, RELAY_TCP6) == RULE_ACTION_BLOCK);
        assert(run_udp());
        assert(guard_ipv6_relay(RULE_ACTION_PROXY, RELAY_UDP6) == RULE_ACTION_PROXY);
        stop_udp();
        assert(WaitForSingleObject(proxy_thread, 5000) == WAIT_OBJECT_0);
        CloseHandle(proxy_thread);
        proxy_thread = NULL;
        closesocket(tcp6);
        assert(ProxyBridge_GetRelayStatus() == 0);
    }
    SOCKET busy6 = socket(AF_INET6, SOCK_DGRAM, 0);
    if (busy6 != INVALID_SOCKET) {
        struct sockaddr_in6 addr = {0};
        addr.sin6_family = AF_INET6;
        addr.sin6_addr = in6addr_loopback;
        addr.sin6_port = htons(LOCAL_UDP_RELAY_PORT);
        assert(bind(busy6, (struct sockaddr *)&addr, sizeof(addr)) == 0);
        assert(run_udp());
        assert(ProxyBridge_GetRelayStatus() == RELAY_UDP4);
        assert(guard_ipv6_relay(RULE_ACTION_PROXY, RELAY_UDP6) == RULE_ACTION_BLOCK);
        stop_udp();
        closesocket(busy6);
    }
    SOCKET first = competitor(TRUE);
    assert(!run_udp());
    UINT16 port = 0;
    DWORD code = ProxyBridge_GetRelayStartError(&port);
    assert(port == LOCAL_UDP_RELAY_PORT);
    assert(code == WSAEACCES || code == WSAEADDRINUSE);
    stop_udp();
    closesocket(first);

    int ipv6_checks = 0;
    for (int i = 0; i < 3; i++) {
        assert(run_udp());
        assert(ProxyBridge_GetRelayStatus() & RELAY_UDP4);
        closesocket(competitor(FALSE));
        if (udp_relay_socket6 != INVALID_SOCKET) {
            assert(ProxyBridge_GetRelayStatus() & RELAY_UDP6);
            SOCKET other = socket(AF_INET6, SOCK_DGRAM, 0);
            int on = 1;
            struct sockaddr_in6 addr = {0};
            assert(other != INVALID_SOCKET);
            assert(setsockopt(other, SOL_SOCKET, SO_REUSEADDR, (const char*)&on, sizeof(on)) == 0);
            addr.sin6_family = AF_INET6;
            addr.sin6_addr = in6addr_loopback;
            addr.sin6_port = htons(LOCAL_UDP_RELAY_PORT);
            assert(bind(other, (struct sockaddr*)&addr, sizeof(addr)) == SOCKET_ERROR);
            int error = WSAGetLastError();
            assert(error == WSAEACCES || error == WSAEADDRINUSE);
            closesocket(other);
            ipv6_checks++;
        }
        stop_udp();
        assert(ProxyBridge_GetRelayStatus() == 0);
    }
    printf("IPv6 exclusive bind checks: %d\n", ipv6_checks);
    WSACleanup();
    printf("UDP %u conflict (%lu), exclusive bind and 3 restarts passed\n", port, code);
    return 0;
}
