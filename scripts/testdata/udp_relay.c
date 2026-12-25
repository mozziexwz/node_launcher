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

int main(void) {
    WSADATA w;
    assert(WSAStartup(MAKEWORD(2, 2), &w) == 0);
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
        closesocket(competitor(FALSE));
        if (udp_relay_socket6 != INVALID_SOCKET) {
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
    }
    printf("IPv6 exclusive bind checks: %d\n", ipv6_checks);
    WSACleanup();
    printf("UDP %u conflict (%lu), exclusive bind and 3 restarts passed\n", port, code);
    return 0;
}
