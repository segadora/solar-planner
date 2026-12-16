package growatt

import "strconv"

// The protocol document's names for the registers the raw dump shows
// ("Growatt Inverter Modbus RTU Protocol II" v1.39, the TL-X/TL-XH tables the
// MOD TL3-XH uses). Units are the document's; where the MOD 10KTL3-XH is known
// to differ (3169 reads in 0.1 V, see Measure) the note says so. A register
// without a name here is reserved or undocumented.

// holdingDocNames are the holding registers the settings catalog doesn't
// cover; holdingNames adds the catalog's.
var holdingDocNames = map[uint16]string{
	31:   "FlashStart: firmware update (command)",
	32:   "Reset user information (command)",
	33:   "Reset to factory settings (command)",
	34:   "Manufacturer information 8 (ASCII)",
	35:   "Manufacturer information 7 (ASCII)",
	36:   "Manufacturer information 6 (ASCII)",
	37:   "Manufacturer information 5 (ASCII)",
	38:   "Manufacturer information 4 (ASCII)",
	39:   "Manufacturer information 3 (ASCII)",
	40:   "Manufacturer information 2 (ASCII)",
	41:   "Manufacturer information 1 (ASCII)",
	90:   "GPRS IP flag",
	93:   "CEI 0-21 Q(V) V1S (0.1 V)",
	94:   "CEI 0-21 Q(V) V2S (0.1 V)",
	95:   "CEI 0-21 Q(V) V1L (0.1 V)",
	96:   "CEI 0-21 Q(V) V2L (0.1 V)",
	97:   "Q(V) lock-in active power (%)",
	98:   "Q(V) lock-out active power (%)",
	99:   "PF curve lock-in grid voltage (0.1 V)",
	100:  "PF curve lock-out grid voltage (0.1 V)",
	101:  "PF adjust value 1 (4096 = 1)",
	102:  "PF adjust value 2 (4096 = 1)",
	103:  "PF adjust value 3 (4096 = 1)",
	104:  "PF adjust value 4 (4096 = 1)",
	105:  "PF adjust value 5 (4096 = 1)",
	106:  "PF adjust value 6 (4096 = 1)",
	107:  "Q(V) reactive power delay (s)",
	108:  "Over-frequency derating delay (50 ms)",
	109:  "Q(V) curve Qmax (0.1 %)",
	110:  "PF line point 1 load (%)",
	111:  "PF line point 1 power factor",
	112:  "PF line point 2 load (%)",
	113:  "PF line point 2 power factor",
	114:  "PF line point 3 load (%)",
	115:  "PF line point 3 power factor",
	116:  "PF line point 4 load (%)",
	117:  "PF line point 4 power factor",
	118:  "Inverter module 4 (SxxBxx)",
	119:  "Inverter module 3 (DxxTxx)",
	120:  "Inverter module 2 (PxxUxx)",
	121:  "Inverter module 1 (Mxxxx power)",
	3018: "Work mode (MIN XH double CT)",
	3020: "Box control inverter order",
	3022: "BDC stop-work bus voltage",
	3023: "Grid type (MIN XH double CT)",
	3046: "US inverter hardware version (ASCII)",
	3058: "Time-of-use period 9 start (US)",
	3059: "Time-of-use period 9 end (US)",
	3067: "Grid first on-grid stop SoC (US)",
	3071: "Battery modules in series/parallel",
	3072: "Pre-PTO function",
	3073: "Charge from generator",
	3074: "Generator on command",
	3077: "Generator rated power (W)",
	3083: "Australian region",
	3095: "BDC reset command",
	3108: "BDC model 4 (SxxBxx)",
	3109: "BDC model 3 (DxxTxx)",
	3110: "BDC model 2 (PxxUxx)",
	3111: "BDC model 1 (Mxxxx)",
	3114: "BDC certification version",
	3120: "BDC number and battery modules in parallel",
	3124: "Clear EMS time settings (command)",
	3250: "Backup box data upload flag",
	3253: "Backup box firmware version",
	3271: "AFCI software version",
}

// inputNames are the input registers of the TL-X/TL-XH tables.
var inputNames = buildInputNames()

func buildInputNames() map[uint16]string {
	m := map[uint16]string{}
	one := func(reg uint16, name string) { m[reg] = name }
	// pair is a u32: high word, then low word.
	pair := func(reg uint16, name string) {
		m[reg] = name + " (high)"
		m[reg+1] = name + " (low)"
	}
	one(3000, "Status: high byte mode, low byte machine status")
	pair(3001, "PV total power (0.1 W)")
	for i, r := range []uint16{3003, 3007, 3011, 3015} {
		n := i + 1
		one(r, pvName(n, "voltage (0.1 V)"))
		one(r+1, pvName(n, "current (0.1 A)"))
		pair(r+2, pvName(n, "power (0.1 W)"))
	}
	pair(3019, "System output power (0.1 W)")
	pair(3021, "Reactive power (0.1 var)")
	pair(3023, "Output power (0.1 W)")
	one(3025, "Grid frequency (0.01 Hz)")
	for i, r := range []uint16{3026, 3030, 3034} {
		ph := string(rune('1' + i))
		one(r, "Phase "+ph+" grid voltage (0.1 V)")
		one(r+1, "Phase "+ph+" output current (0.1 A)")
		pair(r+2, "Phase "+ph+" output power (0.1 VA)")
	}
	one(3038, "Line voltage RS (0.1 V)")
	one(3039, "Line voltage ST (0.1 V)")
	one(3040, "Line voltage TR (0.1 V)")
	pair(3041, "Power from the grid (0.1 W)")
	pair(3043, "Power to the grid (0.1 W)")
	pair(3045, "Load power (0.1 W)")
	pair(3047, "Work time total (0.5 s)")
	pair(3049, "Energy generated today (0.1 kWh)")
	pair(3051, "Energy generated total (0.1 kWh)")
	pair(3053, "PV energy total (0.1 kWh)")
	pair(3055, "PV1 energy today (0.1 kWh)")
	pair(3057, "PV1 energy total (0.1 kWh)")
	pair(3059, "PV2 energy today (0.1 kWh)")
	pair(3061, "PV2 energy total (0.1 kWh)")
	pair(3063, "PV3 energy today (0.1 kWh)")
	pair(3065, "PV3 energy total (0.1 kWh)")
	pair(3067, "Energy from the grid today (0.1 kWh)")
	pair(3069, "Energy from the grid total (0.1 kWh)")
	pair(3071, "Energy to the grid today (0.1 kWh)")
	pair(3073, "Energy to the grid total (0.1 kWh)")
	pair(3075, "Load energy today (0.1 kWh)")
	pair(3077, "Load energy total (0.1 kWh)")
	pair(3079, "PV4 energy today (0.1 kWh)")
	pair(3081, "PV4 energy total (0.1 kWh)")
	pair(3083, "PV energy today (0.1 kWh)")
	one(3086, "Derating mode")
	one(3087, "PV insulation resistance (1 kΩ)")
	one(3088, "DC injection R (0.1 mA)")
	one(3089, "DC injection S (0.1 mA)")
	one(3090, "DC injection T (0.1 mA)")
	one(3091, "Residual current (1 mA)")
	one(3092, "Bus voltage (0.1 V)")
	one(3093, "Inverter temperature (0.1 °C)")
	one(3094, "IPM temperature (0.1 °C)")
	one(3095, "Boost temperature (0.1 °C)")
	one(3096, "Temperature 4 (reserved)")
	one(3097, "Communication board temperature (0.1 °C)")
	one(3098, "P bus voltage (0.1 V)")
	one(3099, "N bus voltage (0.1 V)")
	one(3100, "Output power factor (0–20000)")
	one(3101, "Real output power (%)")
	pair(3102, "Output power limit (0.1 W)")
	one(3104, "Standby flags")
	one(3105, "Fault main code")
	one(3106, "Warning main code")
	one(3107, "Fault sub code")
	one(3108, "Warning sub code")
	one(3111, "AFCI FFT value")
	one(3112, "AFCI status")
	one(3113, "AFCI strength")
	one(3114, "AFCI self-check value")
	one(3115, "Inverter start delay (1 s)")
	pair(3116, "Work time total (0.5 s)")
	one(3118, "BDC connection state")
	one(3119, "Dry contact state")
	pair(3121, "Self-use power (0.1 W)")
	pair(3123, "System energy today (0.1 kWh)")
	pair(3125, "Battery discharge today (0.1 kWh)")
	pair(3127, "Battery discharge total (0.1 kWh)")
	pair(3129, "Battery charge today (0.1 kWh)")
	pair(3131, "Battery charge total (0.1 kWh)")
	pair(3133, "Grid charge today (0.1 kWh)")
	pair(3135, "Grid charge total (0.1 kWh)")
	pair(3137, "System energy total (0.1 kWh)")
	pair(3139, "Self-use energy today (0.1 kWh)")
	pair(3141, "Self-use energy total (0.1 kWh)")
	one(3144, "Priority: 0 load, 1 battery, 2 grid first")
	one(3145, "Backup output frequency (0.01 Hz)")
	for i, r := range []uint16{3146, 3150, 3154} {
		ph := string(rune('1' + i))
		one(r, "Backup phase "+ph+" voltage (0.1 V)")
		one(r+1, "Backup phase "+ph+" current (0.1 A)")
		pair(r+2, "Backup phase "+ph+" power (0.1 VA)")
	}
	pair(3158, "Backup output power (0.1 VA)")
	one(3160, "Backup load (0.1 %)")
	one(3161, "Backup power factor")
	one(3162, "DC voltage (1 mV)")
	one(3164, "New BDC flag")
	one(3165, "Battery derating mode")
	one(3166, "System state: high byte mode, low byte state")
	one(3167, "Battery fault code")
	one(3168, "Battery warning code")
	one(3169, "Battery voltage (0.1 V on the MOD XH; document: 0.01 V)")
	one(3170, "Battery current (signed, 0.1 A)")
	one(3171, "State of charge (%)")
	one(3172, "Total bus voltage (0.1 V)")
	one(3173, "Upper bus voltage (0.1 V)")
	one(3174, "Buck-boost current (0.1 A)")
	one(3175, "LLC current (0.1 A)")
	one(3176, "Battery converter temperature A (0.1 °C)")
	one(3177, "Battery converter temperature B (0.1 °C)")
	pair(3178, "Discharge power (0.1 W)")
	pair(3180, "Charge power (0.1 W)")
	pair(3182, "Battery discharge total (0.1 kWh)")
	pair(3184, "Battery charge total (0.1 kWh)")
	one(3187, "BDC flags")
	one(3188, "Lower bus voltage (0.1 V)")
	one(3189, "BMS cell with the highest voltage")
	one(3190, "BMS cell with the lowest voltage")
	one(3191, "BMS average temperature")
	one(3192, "BMS highest cell temperature (0.1 °C)")
	one(3193, "BMS average temperature (0.1 °C)")
	one(3194, "BMS highest cell temperature")
	one(3195, "BMS average temperature")
	one(3196, "BMS highest SoC (%)")
	one(3197, "BMS lowest SoC (%)")
	one(3198, "Battery modules in parallel")
	one(3199, "BMS derating reason")
	one(3200, "BMS full charge capacity (Ah)")
	one(3201, "BMS remaining capacity (Ah)")
	one(3202, "BMS protection 1")
	one(3203, "BMS warning 1")
	one(3204, "BMS fault 1")
	one(3205, "BMS fault 2")
	one(3210, "Battery insulation check status")
	one(3211, "Battery request flags")
	one(3212, "BMS status")
	one(3213, "BMS protection 2")
	one(3214, "BMS warning 2")
	one(3215, "BMS SoC (%)")
	one(3216, "BMS battery voltage (0.01 V)")
	one(3217, "BMS battery current (0.01 A)")
	one(3218, "BMS highest cell temperature (0.1 °C)")
	one(3219, "BMS maximum charge current (0.01 A)")
	one(3220, "BMS maximum discharge current (0.01 A)")
	one(3221, "BMS cycle count")
	one(3222, "BMS state of health (%)")
	one(3223, "BMS charge voltage limit (0.01 V)")
	one(3224, "BMS discharge voltage limit (0.01 V)")
	one(3225, "BMS warning 3")
	one(3226, "BMS protection 3")
	one(3230, "BMS highest cell voltage (0.001 V)")
	one(3231, "BMS lowest cell voltage (0.001 V)")
	one(3232, "Battery load voltage (0.01 V)")
	for i := uint16(0); i < 16; i++ {
		one(3234+i, "Debug data "+strconv.Itoa(int(i)+1))
	}
	pair(3250, "PV inverter 1 output power")
	pair(3252, "PV inverter 2 output power")
	pair(3254, "PV inverter 1 energy today")
	pair(3256, "PV inverter 2 energy today")
	pair(3258, "PV inverter 1 energy total")
	pair(3260, "PV inverter 2 energy total")
	one(3262, "Battery pack number")
	for i := uint16(0); i < 8; i++ {
		one(3263+i, "Battery pack serial number "+strconv.Itoa(int(i)+1)+" (ASCII)")
	}
	one(3277, "Inverter serial number flag")
	one(3278, "Battery serial number flag")
	one(3279, "Backup box serial number flag")
	one(3280, "Clear today's data flag")
	one(3281, "Backup box bypass status")
	one(3282, "Backup box work mode")
	one(3283, "Backup box fan status")
	one(3284, "Backup box error code")
	one(3285, "Backup box warning code")
	one(3286, "Backup box temperature")
	one(3287, "Backup box grid voltage")
	one(3288, "Backup box grid current")
	pair(3289, "Backup box grid power")
	one(3291, "Backup box grid frequency")
	one(3292, "Backup box generator voltage")
	one(3293, "Backup box generator current")
	pair(3294, "Backup box generator power")
	one(3296, "Backup box generator frequency")
	pair(3297, "Backup box load power")
	one(3299, "Backup box firmware code (ASCII)")
	one(3300, "Backup box firmware code (ASCII)")
	one(3301, "Backup box firmware version")
	for i := uint16(0); i < 15; i++ {
		one(3302+i, "Backup box serial number "+strconv.Itoa(int(i))+" (ASCII)")
	}
	one(3317, "Backup box S phase voltage")
	one(3318, "Backup box T phase voltage")
	one(3319, "Backup box S phase frequency")
	one(3320, "Backup box connected flag")
	one(3321, "Backup box data upload flag")
	one(3322, "Meter connection status")
	one(3323, "SYN installed flag")
	one(3324, "Backup box unbalance current (0.1 A)")
	one(3342, "Inverter relay status")
	one(3343, "Generator relay status")
	return m
}

func pvName(n int, what string) string { return "PV" + strconv.Itoa(n) + " " + what }
