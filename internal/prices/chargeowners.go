package prices

import "strings"

// GridOperator is a grid company (netselskab, "charge owner" in the DataHub
// price list) whose C-customer net tariff is added to the spot price and
// whose feed-in tariff is subtracted from it when exporting.
type GridOperator struct {
	Name        string   `json:"name"`    // short name shown in the dropdown and the price tooltips
	Company     string   `json:"company"` // legal name
	GLN         string   `json:"gln"`
	ChargeCodes []string `json:"charge_codes"` // ChargeTypeCode values (tariff + rebate lines are summed)
	// FeedInCodes are the operator's feed-in tariff ("indfødningstarif")
	// ChargeTypeCodes, summed into Price.FeedIn and subtracted from the spot
	// price for exported energy. Empty when the operator's codes are unknown;
	// the feed-in tariff is then 0.
	FeedInCodes []string `json:"feed_in_codes,omitempty"`
}

// DefaultGridOperator is used when nothing has been chosen, so existing
// installs keep the tariff they were built for.
const DefaultGridOperator = "Cerius"

// GridOperators is the list of charge owners from the Home Assistant
// integration github.com/MTrab/energidataservice
// (custom_components/energidataservice/tariffs/energidataservice/chargeowners.py).
// All of them use ChargeType D03 (tariff).
var GridOperators = []GridOperator{
	{"Radius", "Radius Elnet A/S", "5790000705689", []string{"DT_C_01"}, []string{"DT_C_I"}},
	{"RAH", "RAH Net A/S", "5790000681327", []string{"RAH-C"}, []string{"INDF-CP"}},
	{"Konstant", "Konstant Net A/S - 151", "5790000704842", []string{"C_FBTNTR_B", "C_FBTNTR_R"}, []string{"C_EPTINF_B", "INF_NT_C", "C_EPTINF_R", "INF_NRA_C"}},
	{"Cerius", "Cerius A/S", CeriusGLN, CeriusChargeCodes, []string{"30_C_I"}},
	{"N1", "N1 A/S - 131", "5790001089030", []string{"CD"}, []string{"C INDF", "C INDF R"}},
	{"Dinel", "Dinel A/S", "5790000610099", []string{"TCL>100_02"}, []string{"TC_IND_03", "TC_IND_53"}},
	{"TREFOR El-net", "TREFOR El-net A/S", "5790000392261", []string{"C"}, []string{"IFC"}},
	{"TREFOR El-net Øst", "TREFOR El-net Øst A/S", "5790000706686", []string{"46"}, []string{"57"}},
	{"Elektrus", "Elektrus A/S", "5790000836239", []string{"6000091"}, []string{"6000121"}},
	{"Elnet Midt", "Elnet Midt A/S", "5790001100520", []string{"T3001"}, []string{"33001"}},
	{"Hurup Elværk Net", "Hurup Elværk Net A/S", "5790000610839", []string{"HEV-NT-01T"}, []string{"HEV-NT-21"}},
	{"Veksel", "Veksel A/S", "5790001088217", []string{"NT-10"}, []string{"250"}},
	{"Vores Elnet", "Vores Elnet A/S", "5790000610976", []string{"TNT1009"}, []string{"NTINDF7"}},
	{"Netselskabet Elværk", "Netselskabet Elværk A/S - 331", "5790000681358", []string{"5NCFF"}, []string{"5NCFI", "5RCFI"}},
	{"Nord Energi Net", "Nord Energi Net A/S", "5790000610877", []string{"TAC"}, []string{"TAPRODC"}},
	{"Nordvestjysk Elforsyning (NOE Net)", "NOE Net A/S", "5790000395620", []string{"30030"}, []string{"10085"}},
	{"Ikast El Net", "Ikast El Net A/S", "5790000682102", []string{"IEV-NT-01"}, []string{"27"}},
	{"FLOW Elnet", "FLOW Elnet A/S", "5790000392551", []string{"FE1 NT-01"}, []string{"FE1 IT", "FE1 IT-01"}},
	{"Elinord", "Elinord A/S", "5790001095277", []string{"43300"}, []string{"44300"}},
	{"Hammel Elforsyning Net", "Hammel Elforsyning Net A/S", "5790001090166", []string{"C-Tarif"}, []string{}},
	{"El-net Kongerslev", "El-net Kongerslev A/S", "5790002502699", []string{"C-Tarif"}, []string{"INDF-Tarif"}},
	{"Ravdex", "Ravdex A/S", "5790000836727", []string{"NT-C"}, []string{"INDC"}},
	{"Tarm Elværk Net", "Tarm Elværk Net A/S", "5790000706419", []string{"TEV-NT-01T", "TEV-NT-01R"}, []string{"TEV-NT-21"}},
	{"Zeanet", "Zeanet A/S", "5790001089375", []string{"43110"}, []string{"43106"}},
	{"L-Net", "L-Net A/S", "5790001090111", []string{"3000"}, []string{"8000"}},
	{"Midtfyns Elforsyning", "Midtfyns Elforsyning A.m.b.A", "5790001089023", []string{"TNT15000"}, []string{"TNT15013"}},
	{"Sunds Net", "Sunds Net A.m.b.A", "5790001095444", []string{"SEF-NT-05", "SEF-NT-05R"}, []string{"SEF-NT-31"}},
	{"Aal El-Net", "Aal El-Net A.m.b.A", "5790001095451", []string{"AAL-NT-05", "AAL-NTR05"}, []string{}},
	{"Forsyning Elnet", "Forsyning Elnet A/S", "5790001088309", []string{"STR-NT-03", "STR-NT-02"}, []string{"710"}},
	{"Grindsted Elnet", "Grindsted Elnet A/S", "5790000681105", []string{"GEV-NT-01", "GEV-NTR01", "GEV-NT-11"}, []string{}},
}

// LookupGridOperator finds an operator by name (case-insensitive). An empty
// name is the default operator.
func LookupGridOperator(name string) (GridOperator, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = DefaultGridOperator
	}
	for _, op := range GridOperators {
		if strings.EqualFold(op.Name, name) {
			return op, true
		}
	}
	return GridOperator{}, false
}

// GridOperatorOrDefault is LookupGridOperator that falls back to the default
// operator for an unknown name.
func GridOperatorOrDefault(name string) GridOperator {
	if op, ok := LookupGridOperator(name); ok {
		return op
	}
	op, _ := LookupGridOperator(DefaultGridOperator)
	return op
}

// PriceAreas are the Danish spot price areas: DK1 is west of Storebælt
// (Jutland, Funen), DK2 east (Zealand, Lolland-Falster, Bornholm).
var PriceAreas = []string{"DK1", "DK2"}

// DefaultArea is used when neither the settings page nor PRICE_AREA says
// otherwise.
const DefaultArea = "DK2"

// NormalizeArea returns the canonical form of a price area ("dk1" -> "DK1")
// and whether it is one of PriceAreas. Empty is not valid.
func NormalizeArea(area string) (string, bool) {
	area = strings.ToUpper(strings.TrimSpace(area))
	for _, a := range PriceAreas {
		if a == area {
			return a, true
		}
	}
	return "", false
}
