// Standalone MSVC regression test. See third_party/patches/PATCHES.md.
#include "pb_internal.h"
#ifdef NDEBUG
#error This test requires assertions.
#endif
#include <assert.h>
#include "ProxyBridge.c"

// Exercise the actual worker on loopback without starting WinDivert.
#undef INADDR_ANY
#define INADDR_ANY INADDR_LOOPBACK
#define in6addr_any in6addr_loopback
#include "pb_relay.c"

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

    for (int i = 0; i < 3; i++) {
        assert(run_udp());
        closesocket(competitor(FALSE));
        stop_udp();
    }
    WSACleanup();
    printf("UDP %u conflict (%lu), exclusive bind and 3 restarts passed\n", port, code);
    return 0;
}
