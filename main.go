package main

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	BUFFER_SIZE      = 1024
	PING_INTERVAL    = 5 * time.Second
	RECONNECT_DELAY  = 5 * time.Second
)

type NetworkConfig struct {
	Address   string `toml:"address"`
	Password  string `toml:"password"`
	Talkgroup uint32 `toml:"talkgroup"`
}

type Config struct {
	NetworkA NetworkConfig `toml:"network_a"`
	NetworkB NetworkConfig `toml:"network_b"`
}

type DMRClient struct {
	name          string
	config        NetworkConfig
	conn          *net.UDPConn
	serverAddr    *net.UDPAddr
	repeaterID    uint32
	authenticated bool
	keySent       bool
	nonce         []byte
	mu            sync.RWMutex
	bridge        *Bridge
	running       bool
}

type Bridge struct {
	clientA *DMRClient
	clientB *DMRClient
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println("Usage: OpenDMR_Bridge <config.toml>")
		os.Exit(1)
	}

	var config Config
	if _, err := toml.DecodeFile(os.Args[1], &config); err != nil {
		log.Fatal("Failed to read config:", err)
	}

	log.Printf("OpenDMR_Bridge starting...")
	log.Printf("Network A: %s TG %d", config.NetworkA.Address, config.NetworkA.Talkgroup)
	log.Printf("Network B: %s TG %d", config.NetworkB.Address, config.NetworkB.Talkgroup)
	log.Printf("Bridge: TG %d <-> TG %d", config.NetworkA.Talkgroup, config.NetworkB.Talkgroup)

	bridge := &Bridge{}
	
	clientA := &DMRClient{
		name:       "Network_A",
		config:     config.NetworkA,
		repeaterID: 0x00A00001,
		bridge:     bridge,
	}
	
	clientB := &DMRClient{
		name:       "Network_B",
		config:     config.NetworkB,
		repeaterID: 0x00B00001,
		bridge:     bridge,
	}

	bridge.clientA = clientA
	bridge.clientB = clientB

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		clientA.run()
	}()

	go func() {
		defer wg.Done()
		clientB.run()
	}()

	wg.Wait()
}

func (c *DMRClient) run() {
	for {
		c.running = true
		if err := c.connect(); err != nil {
			log.Printf("[%s] Connection failed: %v, retrying in %v", c.name, err, RECONNECT_DELAY)
			time.Sleep(RECONNECT_DELAY)
			continue
		}

		c.handleConnection()
		
		if c.conn != nil {
			c.conn.Close()
		}
		c.authenticated = false
		log.Printf("[%s] Disconnected, reconnecting in %v", c.name, RECONNECT_DELAY)
		time.Sleep(RECONNECT_DELAY)
	}
}

func (c *DMRClient) connect() error {
	var err error
	c.serverAddr, err = net.ResolveUDPAddr("udp", c.config.Address)
	if err != nil {
		return fmt.Errorf("failed to resolve address: %w", err)
	}

	c.conn, err = net.ListenUDP("udp", nil)
	if err != nil {
		return fmt.Errorf("failed to create UDP socket: %w", err)
	}

	log.Printf("[%s] Connecting to %s", c.name, c.config.Address)
	
	if err := c.sendLogin(); err != nil {
		c.conn.Close()
		return fmt.Errorf("failed to send login: %w", err)
	}

	return nil
}

func (c *DMRClient) handleConnection() {
	buffer := make([]byte, BUFFER_SIZE)
	pingTicker := time.NewTicker(PING_INTERVAL)
	defer pingTicker.Stop()

	// Set short read timeout so we can check ping ticker regularly
	c.conn.SetReadDeadline(time.Now().Add(1 * time.Second))

	for c.running {
		n, _, err := c.conn.ReadFromUDP(buffer)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				// Timeout is normal, check if we need to ping
				select {
				case <-pingTicker.C:
					if c.authenticated {
						c.sendPing()
					}
				default:
				}
				c.conn.SetReadDeadline(time.Now().Add(1 * time.Second))
				continue
			}
			log.Printf("[%s] Read error: %v", c.name, err)
			return
		}

		if n >= 4 {
			data := make([]byte, n)
			copy(data, buffer[:n])
			c.handlePacket(data)
		}

		// Check if we need to send ping
		select {
		case <-pingTicker.C:
			if c.authenticated {
				c.sendPing()
			}
		default:
		}

		c.conn.SetReadDeadline(time.Now().Add(1 * time.Second))
	}
}

func (c *DMRClient) sendLogin() error {
	packet := []byte("RPTL")
	idBytes := make([]byte, 4)
	binary.LittleEndian.PutUint32(idBytes, c.repeaterID)
	packet = append(packet, idBytes...)
	
	_, err := c.conn.WriteToUDP(packet, c.serverAddr)
	if err != nil {
		return err
	}
	
	log.Printf("[%s] Sent login (ID: %d)", c.name, c.repeaterID)
	return nil
}

func (c *DMRClient) sendKey() error {
	// Hash the nonce + password (DMR authentication standard)
	hashInput := append(c.nonce, []byte(c.config.Password)...)
	hash := sha256.Sum256(hashInput)
	
	packet := []byte("RPTK")
	idBytes := make([]byte, 4)
	binary.LittleEndian.PutUint32(idBytes, c.repeaterID)
	packet = append(packet, idBytes...)
	packet = append(packet, hash[:]...)
	
	_, err := c.conn.WriteToUDP(packet, c.serverAddr)
	if err != nil {
		return err
	}
	
	log.Printf("[%s] Sent authentication key (hash of nonce+password)", c.name)
	return nil
}

func (c *DMRClient) sendPing() {
	packet := []byte("RPTP")
	idBytes := make([]byte, 4)
	binary.LittleEndian.PutUint32(idBytes, c.repeaterID)
	packet = append(packet, idBytes...)
	
	c.conn.WriteToUDP(packet, c.serverAddr)
	log.Printf("[%s] Sent PING", c.name)
}

func (c *DMRClient) handlePacket(data []byte) {
	if len(data) < 4 {
		return
	}

	signature := string(data[:4])
	
	// Log all packets for debugging
	log.Printf("[%s] RX: %s (len=%d) hex=%x", c.name, signature, len(data), data[:min(len(data), 20)])

	switch signature {
	case "DMRD":
		c.handleDMRData(data)
	case "RPTA":
		c.handleRPTACK(data)
	case "MSTP":
		// MSTPONG - keep alive response
	default:
		// Already logged above
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (c *DMRClient) handleRPTACK(data []byte) {
	log.Printf("[%s] Received RPTACK (len=%d) authenticated=%v keySent=%v", c.name, len(data), c.authenticated, c.keySent)
	
	if !c.keySent && len(data) >= 10 {
		// First RPTACK contains the nonce challenge
		c.nonce = data[6:10]
		log.Printf("[%s] Received challenge nonce: %x", c.name, c.nonce)
		
		if err := c.sendKey(); err != nil {
			log.Printf("[%s] Failed to send key: %v", c.name, err)
			return
		}
		c.keySent = true
		return
	}

	// Second RPTACK confirms authentication
	if c.keySent && !c.authenticated {
		c.mu.Lock()
		c.authenticated = true
		c.mu.Unlock()
		
		log.Printf("[%s] *** AUTHENTICATED ***", c.name)
		
		go c.sendConfig()
	}
}

func (c *DMRClient) sendConfig() {
	time.Sleep(100 * time.Millisecond)
	
	packet := []byte("RPTC")
	idBytes := make([]byte, 4)
	binary.LittleEndian.PutUint32(idBytes, c.repeaterID)
	packet = append(packet, idBytes...)
	
	c.conn.WriteToUDP(packet, c.serverAddr)
	log.Printf("[%s] Sent config", c.name)
}

func (c *DMRClient) handleDMRData(data []byte) {
	if len(data) < 55 {
		return
	}

	srcID := uint32(data[5])<<16 | uint32(data[6])<<8 | uint32(data[7])
	dstID := uint32(data[8])<<16 | uint32(data[9])<<8 | uint32(data[10])
	frameType := data[15] & 0x3F
	streamID := binary.BigEndian.Uint32(data[16:20])

	// Only forward traffic TO our configured talkgroup (prevent loopback)
	if dstID != c.config.Talkgroup {
		return
	}

	if frameType == 0x21 {
		log.Printf("[%s] Voice transmission: SRC=%d -> TG=%d (Stream %d) - forwarding", 
			c.name, srcID, dstID, streamID)
	}

	c.bridge.forward(c, data, srcID, dstID)
}

func (b *Bridge) forward(from *DMRClient, data []byte, srcID, dstID uint32) {
	var to *DMRClient
	var newDstID uint32

	if from == b.clientA {
		to = b.clientB
		newDstID = b.clientB.config.Talkgroup
	} else {
		to = b.clientA
		newDstID = b.clientA.config.Talkgroup
	}

	to.mu.RLock()
	if !to.authenticated {
		to.mu.RUnlock()
		return
	}
	to.mu.RUnlock()

	bridgedFrame := make([]byte, len(data))
	copy(bridgedFrame, data)

	// Rewrite destination talkgroup
	bridgedFrame[8] = byte((newDstID >> 16) & 0xFF)
	bridgedFrame[9] = byte((newDstID >> 8) & 0xFF)
	bridgedFrame[10] = byte(newDstID & 0xFF)

	// Update repeater ID
	binary.LittleEndian.PutUint32(bridgedFrame[11:15], to.repeaterID)

	// Update LC data in voice header/terminator frames
	frameType := bridgedFrame[15] & 0x3F
	if frameType == 0x21 || frameType == 0x22 {
		if len(bridgedFrame) >= 33 {
			bridgedFrame[23] = byte((newDstID >> 16) & 0xFF)
			bridgedFrame[24] = byte((newDstID >> 8) & 0xFF)
			bridgedFrame[25] = byte(newDstID & 0xFF)
		}
	}

	to.conn.WriteToUDP(bridgedFrame, to.serverAddr)
}
