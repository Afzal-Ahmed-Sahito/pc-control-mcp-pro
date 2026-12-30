//go:build windows

package platform

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Pure-Go COM client for Windows UI Automation (UIAutomationCore via ole32/oleaut32).
// Runs on a dedicated MTA OS thread with IUIAutomationCacheRequest + AutomationElementMode_None
// + FindAllBuildCache for fast tree snapshots, and AutomationElementMode_Full for direct
// native UIA pattern execution (Invoke, Value, Toggle, SelectionItem, ExpandCollapse, ScrollItem).

var (
	clsidCUIAutomation = windows.GUID{
		Data1: 0xff48dba4,
		Data2: 0x60ef,
		Data3: 0x4201,
		Data4: [8]byte{0xaa, 0x87, 0x54, 0x10, 0x3e, 0xef, 0x59, 0x4e},
	}
	iidIUIAutomation = windows.GUID{
		Data1: 0x30cbe57d,
		Data2: 0xd9d0,
		Data3: 0x452a,
		Data4: [8]byte{0xab, 0x13, 0x7a, 0xc5, 0xac, 0x48, 0x25, 0xee},
	}
	iidUIAInvokePattern = windows.GUID{
		Data1: 0xfb377fbe,
		Data2: 0x8ea6,
		Data3: 0x46d5,
		Data4: [8]byte{0x9c, 0x73, 0x64, 0x99, 0x64, 0x2d, 0x30, 0x59},
	}
	iidUIAValuePattern = windows.GUID{
		Data1: 0xa94cd8b1,
		Data2: 0x0844,
		Data3: 0x4cd6,
		Data4: [8]byte{0x9d, 0x2d, 0x64, 0x05, 0x37, 0xab, 0x39, 0xe9},
	}
	iidUIATogglePattern = windows.GUID{
		Data1: 0x94cf8058,
		Data2: 0x9b8d,
		Data3: 0x4ab9,
		Data4: [8]byte{0x8b, 0xfd, 0x4c, 0xd0, 0xa3, 0x3c, 0x8c, 0x70},
	}
	iidUIASelectionItemPattern = windows.GUID{
		Data1: 0xa8efa66a,
		Data2: 0x0fda,
		Data3: 0x421a,
		Data4: [8]byte{0x91, 0x94, 0x38, 0x02, 0x1f, 0x35, 0x78, 0xea},
	}
	iidUIAExpandCollapsePattern = windows.GUID{
		Data1: 0x619be086,
		Data2: 0x1f4e,
		Data3: 0x4ee4,
		Data4: [8]byte{0xba, 0xfa, 0x21, 0x01, 0x28, 0x73, 0x87, 0x30},
	}
	iidUIAScrollItemPattern = windows.GUID{
		Data1: 0xb488300f,
		Data2: 0xd015,
		Data3: 0x4f19,
		Data4: [8]byte{0x9c, 0x29, 0xbb, 0x59, 0x5e, 0x36, 0x45, 0xef},
	}
)

const (
	clsctxInprocServer = 0x1

	uiaTreeScopeElement     = 0x1
	uiaTreeScopeDescendants = 0x4

	uiaAutomationElementModeNone = 0x0
	uiaAutomationElementModeFull = 0x1

	// Core UIA property IDs
	uiaPropBoundingRectangle = 30001
	uiaPropControlType       = 30003
	uiaPropName              = 30005
	uiaPropHasKeyboardFocus  = 30008
	uiaPropIsEnabled         = 30010
	uiaPropAutomationID      = 30011
	uiaPropClassName         = 30012
	uiaPropHelpText          = 30013
	uiaPropIsOffscreen       = 30022

	// Pattern availability property IDs
	uiaPropIsExpandCollapsePatternAvail = 30028
	uiaPropIsInvokePatternAvail         = 30031
	uiaPropIsScrollItemPatternAvail     = 30034
	uiaPropIsSelectionItemPatternAvail  = 30036
	uiaPropIsTogglePatternAvail         = 30041
	uiaPropIsValuePatternAvail          = 30043

	// Pattern state property IDs
	uiaPropValueValue              = 30045
	uiaPropSelectionItemIsSelected = 30079
	uiaPropToggleState             = 30086

	// Control pattern IDs
	uiaPatternInvoke         = 10000
	uiaPatternValue          = 10002
	uiaPatternExpandCollapse = 10005
	uiaPatternSelectionItem  = 10010
	uiaPatternToggle         = 10015
	uiaPatternScrollItem     = 10017

	vtEmpty = 0
	vtI4    = 3
	vtBSTR  = 8
	vtBool  = 11
)

// Exact 64-bit Windows COM VARIANT layout (24 bytes on amd64/arm64).
type comVariant struct {
	VT        uint16
	Reserved1 uint16
	Reserved2 uint16
	Reserved3 uint16
	Data      [16]byte
}

func makeVariantBool(v bool) comVariant {
	var out comVariant
	out.VT = vtBool
	if v {
		// VARIANT_TRUE is -1 (0xFFFF).
		out.Data[0] = 0xFF
		out.Data[1] = 0xFF
	}
	return out
}

func makeVariantI4(v int32) comVariant {
	var out comVariant
	out.VT = vtI4
	binary.LittleEndian.PutUint32(out.Data[:4], uint32(v))
	return out
}

func clearVariant(v *comVariant) {
	if v != nil && v.VT != vtEmpty {
		_, _, _ = procVariantClear.Call(uintptr(unsafe.Pointer(v)))
	}
}

func variantBool(v *comVariant) (bool, bool) {
	if v == nil || v.VT != vtBool {
		return false, false
	}
	raw := binary.LittleEndian.Uint16(v.Data[:2])
	return raw != 0, true
}

func variantI4(v *comVariant) (int32, bool) {
	if v == nil || v.VT != vtI4 {
		return 0, false
	}
	return int32(binary.LittleEndian.Uint32(v.Data[:4])), true
}

func variantBSTR(v *comVariant) (string, bool) {
	if v == nil || v.VT != vtBSTR {
		return "", false
	}
	bstr := *(**uint16)(unsafe.Pointer(&v.Data[0]))
	if bstr == nil {
		return "", true
	}
	n, _, _ := procSysStringLen.Call(uintptr(unsafe.Pointer(bstr)))
	if n == 0 {
		return "", true
	}
	return windows.UTF16ToString(unsafe.Slice(bstr, int(n))), true
}

// COM vtable wrappers typed as Go pointers to avoid uintptr->unsafe.Pointer conversions.
type comObject struct {
	vtbl *[96]uintptr
}

const (
	// IUnknown
	vtblRelease = 2

	// IUIAutomation
	vtblUIAElementFromHandle               = 6
	vtblUIAElementFromPoint                = 7
	vtblUIAGetFocusedElement               = 8
	vtblUIAElementFromPointBuildCache      = 11
	vtblUIAGetFocusedElementBuildCache     = 12
	vtblUIACreateCacheRequest              = 20
	vtblUIACreatePropertyCondition         = 23
	vtblUIACreateAndCondition              = 25
	vtblUIACreateOrConditionFromNativeArr  = 30

	// IUIAutomationCacheRequest
	vtblCRAddProperty              = 3
	vtblCRPutTreeScope             = 7
	vtblCRPutAutomationElementMode = 11

	// IUIAutomationElement (verified against uiautomationclient.idl)
	vtblElemSetFocus                  = 3
	vtblElemFindAllBuildCache         = 8
	vtblElemGetCachedPropertyValue    = 12
	vtblElemGetCurrentPatternAs       = 14
	vtblElemGetCachedControlType      = 53
	vtblElemGetCachedName             = 55
	vtblElemGetCachedHasKeyboardFocus = 58
	vtblElemGetCachedIsEnabled        = 60
	vtblElemGetCachedAutomationID     = 61
	vtblElemGetCachedClassName        = 62
	vtblElemGetCachedHelpText         = 63
	vtblElemGetCachedBoundingRect     = 75

	// IUIAutomationElementArray
	vtblArrGetLength  = 3
	vtblArrGetElement = 4

	// Control pattern methods (after IUnknown 0..2)
	vtblInvokePatternInvoke              = 3
	vtblValuePatternSetValue             = 3
	vtblValuePatternGetCurrentValue      = 4
	vtblTogglePatternToggle              = 3
	vtblTogglePatternGetCurrentState     = 4
	vtblSelectionItemPatternSelect       = 3
	vtblExpandCollapsePatternExpand      = 3
	vtblExpandCollapsePatternCollapse    = 4
	vtblScrollItemPatternScrollIntoView  = 3
)

func comRelease(obj *comObject) {
	if obj != nil {
		syscall.SyscallN(obj.vtbl[vtblRelease], uintptr(unsafe.Pointer(obj)))
	}
}

func hrFailed(hr uintptr) bool {
	return int32(hr) < 0
}

func readAndFreeBSTR(bstr *uint16) string {
	if bstr == nil {
		return ""
	}
	defer procSysFreeString.Call(uintptr(unsafe.Pointer(bstr)))
	n, _, _ := procSysStringLen.Call(uintptr(unsafe.Pointer(bstr)))
	if n == 0 {
		return ""
	}
	return windows.UTF16ToString(unsafe.Slice(bstr, int(n)))
}

func allocBSTR(s string) (uintptr, error) {
	u16, err := windows.UTF16PtrFromString(s)
	if err != nil {
		return 0, err
	}
	r, _, _ := procSysAllocString.Call(uintptr(unsafe.Pointer(u16)))
	runtime.KeepAlive(u16)
	if r == 0 {
		return 0, errors.New("SysAllocString failed")
	}
	return r, nil
}

func packWinPoint(x, y int) uintptr {
	return uintptr(uint32(int32(x))) | (uintptr(uint32(int32(y))) << 32)
}

func toggleStateName(state int32) string {
	switch state {
	case 0:
		return "off"
	case 1:
		return "on"
	case 2:
		return "indeterminate"
	default:
		return ""
	}
}

var interactiveControlTypeIDs = []int32{
	50000, // Button
	50004, // Edit
	50003, // ComboBox
	50002, // CheckBox
	50013, // RadioButton
	50011, // MenuItem
	50019, // TabItem
	50005, // Hyperlink
	50007, // ListItem
	50024, // TreeItem
	50015, // Slider
	50031, // SplitButton
	50029, // DataItem
	50030, // Document
}

var uiaControlTypeNames = map[int32]string{
	50000: "Button",
	50001: "Calendar",
	50002: "CheckBox",
	50003: "ComboBox",
	50004: "Edit",
	50005: "Hyperlink",
	50006: "Image",
	50007: "ListItem",
	50008: "List",
	50009: "Menu",
	50010: "MenuBar",
	50011: "MenuItem",
	50012: "ProgressBar",
	50013: "RadioButton",
	50014: "ScrollBar",
	50015: "Slider",
	50016: "Spinner",
	50017: "StatusBar",
	50018: "Tab",
	50019: "TabItem",
	50020: "Text",
	50021: "ToolBar",
	50022: "ToolTip",
	50023: "Tree",
	50024: "TreeItem",
	50025: "Custom",
	50026: "Group",
	50027: "Thumb",
	50028: "DataGrid",
	50029: "DataItem",
	50030: "Document",
	50031: "SplitButton",
	50032: "Window",
	50033: "Pane",
	50034: "Header",
	50035: "HeaderItem",
	50036: "Table",
	50037: "TitleBar",
	50038: "Separator",
	50039: "SemanticZoom",
	50040: "AppBar",
}

func uiaControlTypeName(id int32) string {
	if name, ok := uiaControlTypeNames[id]; ok {
		return name
	}
	return fmt.Sprintf("ControlType(%d)", id)
}

func cleanUIAText(s string) string {
	if s == "" {
		return ""
	}
	needsClean := false
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 {
			needsClean = true
			break
		}
	}
	if !needsClean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 {
			b.WriteByte(' ')
		} else {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func isASCIIWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

// normalizeUIAQuery normalizes UIA search queries:
// lowercase, smart quotes -> ASCII quotes, collapsed whitespace.
// Uses a zero-alloc fast path for already-normalized ASCII strings.
func normalizeUIAQuery(s string) string {
	start := 0
	end := len(s)
	for start < end && isASCIIWhitespace(s[start]) {
		start++
	}
	for end > start && isASCIIWhitespace(s[end-1]) {
		end--
	}
	if start == end {
		return ""
	}
	s = s[start:end]

	hasNonASCII := false
	needsTransform := false
	prevSpace := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			hasNonASCII = true
			needsTransform = true
			break
		}
		if c >= 'A' && c <= 'Z' {
			needsTransform = true
			prevSpace = false
			continue
		}
		if c == ' ' {
			if prevSpace {
				needsTransform = true
			}
			prevSpace = true
			continue
		}
		if isASCIIWhitespace(c) {
			needsTransform = true
			prevSpace = true
			continue
		}
		prevSpace = false
	}
	if !needsTransform {
		return s
	}

	if !hasNonASCII {
		buf := make([]byte, 0, len(s))
		prevSpace = false
		for i := 0; i < len(s); i++ {
			c := s[i]
			if isASCIIWhitespace(c) {
				if !prevSpace && len(buf) > 0 {
					buf = append(buf, ' ')
					prevSpace = true
				}
				continue
			}
			prevSpace = false
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			buf = append(buf, c)
		}
		return string(buf)
	}

	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	prevSpace = false
	for _, r := range s {
		switch r {
		case '\u2018', '\u2019':
			r = '\''
		case '\u201C', '\u201D':
			r = '"'
		}
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' || r == '\v' {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

type comUIAReqKind int

const (
	comUIAReqInspect comUIAReqKind = iota
	comUIAReqAction
	comUIAReqReadText
)

type comUIAReq struct {
	kind            comUIAReqKind
	hwnd            uintptr
	maxElements     int
	interactiveOnly bool
	query           string
	pointX          int
	pointY          int
	hasPoint        bool
	focusedOnly     bool
	explicitTarget  bool
	selectionOnly   bool
	maxChars        int
	actionReq       UIActionRequest
	resCh           chan comUIARes
}

type comUIARes struct {
	elems      []UIElement
	actionRes  *UIActionResult
	text       string
	textMethod string
	err        error
}

type comUIAWorker struct {
	mu      sync.Mutex
	closed  bool
	reqCh   chan comUIAReq
	stopCh  chan struct{}
	doneCh  chan struct{}
	initErr error
}

func (w *comUIAWorker) ensureStarted() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("COM UIA worker closed")
	}
	if w.reqCh != nil {
		return w.initErr
	}
	if w.initErr != nil {
		return w.initErr
	}

	reqCh := make(chan comUIAReq)
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	readyCh := make(chan error, 1)

	go w.runLoop(reqCh, stopCh, doneCh, readyCh)
	err := <-readyCh
	if err != nil {
		<-doneCh
		w.initErr = err
		return err
	}
	w.reqCh = reqCh
	w.stopCh = stopCh
	w.doneCh = doneCh
	return nil
}

func (w *comUIAWorker) warmup() error {
	return w.ensureStarted()
}

const comUIACloseTimeout = 2 * time.Second

func (w *comUIAWorker) close() {
	w.closeWithTimeout(comUIACloseTimeout)
}

func (w *comUIAWorker) closeWithTimeout(timeout time.Duration) {
	w.mu.Lock()
	w.closed = true
	stopCh := w.stopCh
	doneCh := w.doneCh
	w.reqCh = nil
	w.stopCh = nil
	w.doneCh = nil
	w.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	if doneCh != nil {
		if timeout <= 0 {
			<-doneCh
			return
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-doneCh:
		case <-timer.C:
		}
	}
}

func (w *comUIAWorker) dispatch(ctx context.Context, req comUIAReq) (comUIARes, error) {
	if err := w.ensureStarted(); err != nil {
		return comUIARes{}, err
	}
	w.mu.Lock()
	if w.closed || w.reqCh == nil {
		w.mu.Unlock()
		return comUIARes{}, errors.New("COM UIA worker closed")
	}
	reqCh := w.reqCh
	stopCh := w.stopCh
	w.mu.Unlock()

	req.resCh = make(chan comUIARes, 1)

	timeout := time.NewTimer(8 * time.Second)
	defer timeout.Stop()

	select {
	case reqCh <- req:
	case <-stopCh:
		return comUIARes{}, errors.New("COM UIA worker closed")
	case <-timeout.C:
		return comUIARes{}, errors.New("COM UIA worker busy/timed out")
	case <-ctx.Done():
		return comUIARes{}, ctx.Err()
	}

	select {
	case res := <-req.resCh:
		return res, res.err
	case <-stopCh:
		return comUIARes{}, errors.New("COM UIA worker closed")
	case <-timeout.C:
		return comUIARes{}, errors.New("COM UIA operation timed out")
	case <-ctx.Done():
		return comUIARes{}, ctx.Err()
	}
}

func (w *comUIAWorker) query(ctx context.Context, hwnd uintptr, maxElements int, interactiveOnly bool, filterQuery string) ([]UIElement, error) {
	return w.queryOpts(ctx, hwnd, UIInspectOptions{
		MaxElements:     maxElements,
		InteractiveOnly: interactiveOnly,
		Query:           filterQuery,
	})
}

func (w *comUIAWorker) queryOpts(ctx context.Context, hwnd uintptr, opts UIInspectOptions) ([]UIElement, error) {
	res, err := w.dispatch(ctx, comUIAReq{
		kind:            comUIAReqInspect,
		hwnd:            hwnd,
		maxElements:     opts.MaxElements,
		interactiveOnly: opts.InteractiveOnly,
		query:           opts.Query,
		pointX:          opts.PointX,
		pointY:          opts.PointY,
		hasPoint:        opts.HasPoint,
		focusedOnly:     opts.FocusedOnly,
	})
	if err != nil {
		return nil, err
	}
	return res.elems, nil
}

func (w *comUIAWorker) performAction(ctx context.Context, hwnd uintptr, req UIActionRequest) (*UIActionResult, error) {
	res, err := w.dispatch(ctx, comUIAReq{
		kind:      comUIAReqAction,
		hwnd:      hwnd,
		actionReq: req,
	})
	if err != nil {
		return nil, err
	}
	return res.actionRes, nil
}

func (w *comUIAWorker) readText(ctx context.Context, hwnd uintptr, explicitTarget, selectionOnly bool, maxChars int) (string, string, error) {
	res, err := w.dispatch(ctx, comUIAReq{
		kind:           comUIAReqReadText,
		hwnd:           hwnd,
		explicitTarget: explicitTarget,
		selectionOnly:  selectionOnly,
		maxChars:       maxChars,
	})
	if err != nil {
		return "", "", err
	}
	return res.text, res.textMethod, nil
}

type comUIASession struct {
	uia             *comObject
	cacheReq        *comObject // AutomationElementMode_None for fast inspection
	cacheReqFull    *comObject // AutomationElementMode_Full for live pattern execution
	notOffscreen    *comObject
	interactiveCond *comObject
}

func (s *comUIASession) release() {
	comRelease(s.interactiveCond)
	comRelease(s.notOffscreen)
	comRelease(s.cacheReqFull)
	comRelease(s.cacheReq)
	comRelease(s.uia)
}

var cachedUIAPropIDs = []int32{
	uiaPropName,
	uiaPropAutomationID,
	uiaPropControlType,
	uiaPropBoundingRectangle,
	uiaPropIsEnabled,
	uiaPropIsOffscreen,
	uiaPropHasKeyboardFocus,
	uiaPropClassName,
	uiaPropHelpText,
	uiaPropValueValue,
	uiaPropToggleState,
	uiaPropSelectionItemIsSelected,
	uiaPropIsInvokePatternAvail,
	uiaPropIsValuePatternAvail,
	uiaPropIsTogglePatternAvail,
	uiaPropIsSelectionItemPatternAvail,
	uiaPropIsExpandCollapsePatternAvail,
	uiaPropIsScrollItemPatternAvail,
}

func createUIACacheRequest(uia *comObject, mode uintptr) (*comObject, error) {
	var cr *comObject
	hr, _, _ := syscall.SyscallN(uia.vtbl[vtblUIACreateCacheRequest], uintptr(unsafe.Pointer(uia)), uintptr(unsafe.Pointer(&cr)))
	if hrFailed(hr) || cr == nil {
		return nil, fmt.Errorf("CreateCacheRequest failed: 0x%X", uint32(hr))
	}
	for _, propID := range cachedUIAPropIDs {
		hr, _, _ = syscall.SyscallN(cr.vtbl[vtblCRAddProperty], uintptr(unsafe.Pointer(cr)), uintptr(propID))
		if hrFailed(hr) {
			comRelease(cr)
			return nil, fmt.Errorf("CacheRequest.AddProperty(%d) failed: 0x%X", propID, uint32(hr))
		}
	}
	_, _, _ = syscall.SyscallN(cr.vtbl[vtblCRPutTreeScope], uintptr(unsafe.Pointer(cr)), uiaTreeScopeElement)
	_, _, _ = syscall.SyscallN(cr.vtbl[vtblCRPutAutomationElementMode], uintptr(unsafe.Pointer(cr)), mode)
	return cr, nil
}

func initCOMUIASession() (*comUIASession, error) {
	var uia *comObject
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidCUIAutomation)),
		0,
		clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidIUIAutomation)),
		uintptr(unsafe.Pointer(&uia)),
	)
	if hrFailed(hr) || uia == nil {
		return nil, fmt.Errorf("CoCreateInstance(CUIAutomation) failed: 0x%X", uint32(hr))
	}

	sess := &comUIASession{uia: uia}
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			sess.release()
		}
	}()

	var err error
	sess.cacheReq, err = createUIACacheRequest(uia, uiaAutomationElementModeNone)
	if err != nil {
		return nil, err
	}
	sess.cacheReqFull, err = createUIACacheRequest(uia, uiaAutomationElementModeFull)
	if err != nil {
		return nil, err
	}

	// IsOffscreen == false condition.
	vFalse := makeVariantBool(false)
	hr, _, _ = syscall.SyscallN(
		uia.vtbl[vtblUIACreatePropertyCondition],
		uintptr(unsafe.Pointer(uia)),
		uintptr(uiaPropIsOffscreen),
		uintptr(unsafe.Pointer(&vFalse)),
		uintptr(unsafe.Pointer(&sess.notOffscreen)),
	)
	runtime.KeepAlive(&vFalse)
	if hrFailed(hr) || sess.notOffscreen == nil {
		return nil, fmt.Errorf("CreatePropertyCondition(IsOffscreen) failed: 0x%X", uint32(hr))
	}

	// Interactive control types OR condition, ANDed with IsOffscreen == false.
	typeConds := make([]*comObject, 0, len(interactiveControlTypeIDs))
	defer func() {
		for _, c := range typeConds {
			comRelease(c)
		}
	}()
	for _, ct := range interactiveControlTypeIDs {
		vCT := makeVariantI4(ct)
		var c *comObject
		hr, _, _ = syscall.SyscallN(
			uia.vtbl[vtblUIACreatePropertyCondition],
			uintptr(unsafe.Pointer(uia)),
			uintptr(uiaPropControlType),
			uintptr(unsafe.Pointer(&vCT)),
			uintptr(unsafe.Pointer(&c)),
		)
		runtime.KeepAlive(&vCT)
		if hrFailed(hr) || c == nil {
			return nil, fmt.Errorf("CreatePropertyCondition(ControlType=%d) failed: 0x%X", ct, uint32(hr))
		}
		typeConds = append(typeConds, c)
	}

	var orCond *comObject
	hr, _, _ = syscall.SyscallN(
		uia.vtbl[vtblUIACreateOrConditionFromNativeArr],
		uintptr(unsafe.Pointer(uia)),
		uintptr(unsafe.Pointer(&typeConds[0])),
		uintptr(len(typeConds)),
		uintptr(unsafe.Pointer(&orCond)),
	)
	if hrFailed(hr) || orCond == nil {
		return nil, fmt.Errorf("CreateOrConditionFromNativeArray failed: 0x%X", uint32(hr))
	}
	defer comRelease(orCond)

	hr, _, _ = syscall.SyscallN(
		uia.vtbl[vtblUIACreateAndCondition],
		uintptr(unsafe.Pointer(uia)),
		uintptr(unsafe.Pointer(sess.notOffscreen)),
		uintptr(unsafe.Pointer(orCond)),
		uintptr(unsafe.Pointer(&sess.interactiveCond)),
	)
	if hrFailed(hr) || sess.interactiveCond == nil {
		return nil, fmt.Errorf("CreateAndCondition failed: 0x%X", uint32(hr))
	}

	cleanupOnErr = false
	return sess, nil
}

func getCachedPropVariant(el *comObject, propID int32) (comVariant, bool) {
	var v comVariant
	hr, _, _ := syscall.SyscallN(
		el.vtbl[vtblElemGetCachedPropertyValue],
		uintptr(unsafe.Pointer(el)),
		uintptr(propID),
		uintptr(unsafe.Pointer(&v)),
	)
	if hrFailed(hr) {
		return comVariant{}, false
	}
	return v, true
}

func extractCachedUIElement(el *comObject) (UIElement, bool) {
	var rect winRect
	hrRect, _, _ := syscall.SyscallN(el.vtbl[vtblElemGetCachedBoundingRect], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&rect)))
	w := int(rect.Right - rect.Left)
	h := int(rect.Bottom - rect.Top)
	if hrFailed(hrRect) || w <= 1 || h <= 1 {
		return UIElement{}, false
	}

	var nameBSTR *uint16
	_, _, _ = syscall.SyscallN(el.vtbl[vtblElemGetCachedName], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&nameBSTR)))
	name := cleanUIAText(readAndFreeBSTR(nameBSTR))

	var aidBSTR *uint16
	_, _, _ = syscall.SyscallN(el.vtbl[vtblElemGetCachedAutomationID], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&aidBSTR)))
	aid := cleanUIAText(readAndFreeBSTR(aidBSTR))

	var clsBSTR *uint16
	_, _, _ = syscall.SyscallN(el.vtbl[vtblElemGetCachedClassName], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&clsBSTR)))
	clsName := cleanUIAText(readAndFreeBSTR(clsBSTR))

	var helpBSTR *uint16
	_, _, _ = syscall.SyscallN(el.vtbl[vtblElemGetCachedHelpText], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&helpBSTR)))
	helpText := cleanUIAText(readAndFreeBSTR(helpBSTR))
	if len(helpText) > 120 {
		helpText = helpText[:120]
	}

	var ctID int32
	var enabled int32
	var focused int32
	_, _, _ = syscall.SyscallN(el.vtbl[vtblElemGetCachedControlType], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&ctID)))
	_, _, _ = syscall.SyscallN(el.vtbl[vtblElemGetCachedIsEnabled], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&enabled)))
	_, _, _ = syscall.SyscallN(el.vtbl[vtblElemGetCachedHasKeyboardFocus], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&focused)))

	var patterns []string
	checkAvail := func(propID int32, label string) bool {
		v, ok := getCachedPropVariant(el, propID)
		if !ok {
			return false
		}
		defer clearVariant(&v)
		if b, valid := variantBool(&v); valid && b {
			patterns = append(patterns, label)
			return true
		}
		return false
	}

	checkAvail(uiaPropIsInvokePatternAvail, "invoke")
	hasValue := checkAvail(uiaPropIsValuePatternAvail, "value")
	hasToggle := checkAvail(uiaPropIsTogglePatternAvail, "toggle")
	hasSel := checkAvail(uiaPropIsSelectionItemPatternAvail, "select")
	checkAvail(uiaPropIsExpandCollapsePatternAvail, "expand")
	checkAvail(uiaPropIsScrollItemPatternAvail, "scroll_into_view")

	var valueStr string
	if hasValue {
		if v, ok := getCachedPropVariant(el, uiaPropValueValue); ok {
			if s, valid := variantBSTR(&v); valid {
				valueStr = cleanUIAText(s)
				if len(valueStr) > 160 {
					valueStr = valueStr[:160]
				}
			}
			clearVariant(&v)
		}
	}

	var toggleStr string
	if hasToggle {
		if v, ok := getCachedPropVariant(el, uiaPropToggleState); ok {
			if st, valid := variantI4(&v); valid {
				toggleStr = toggleStateName(st)
			}
			clearVariant(&v)
		}
	}

	var isSelected *bool
	if hasSel {
		if v, ok := getCachedPropVariant(el, uiaPropSelectionItemIsSelected); ok {
			if b, valid := variantBool(&v); valid {
				val := b
				isSelected = &val
			}
			clearVariant(&v)
		}
	}

	x := int(rect.Left)
	y := int(rect.Top)
	return UIElement{
		Name:         name,
		ControlType:  uiaControlTypeName(ctID),
		AutomationID: aid,
		ClassName:    clsName,
		Value:        valueStr,
		ToggleState:  toggleStr,
		IsSelected:   isSelected,
		Focused:      focused != 0,
		HelpText:     helpText,
		Patterns:     patterns,
		X:            x,
		Y:            y,
		Width:        w,
		Height:       h,
		CenterX:      x + w/2,
		CenterY:      y + h/2,
		Enabled:      enabled != 0,
	}, true
}

func (s *comUIASession) inspect(req comUIAReq) ([]UIElement, error) {
	if req.focusedOnly {
		var el *comObject
		hr, _, _ := syscall.SyscallN(
			s.uia.vtbl[vtblUIAGetFocusedElementBuildCache],
			uintptr(unsafe.Pointer(s.uia)),
			uintptr(unsafe.Pointer(s.cacheReq)),
			uintptr(unsafe.Pointer(&el)),
		)
		if hrFailed(hr) || el == nil {
			return []UIElement{}, nil
		}
		defer comRelease(el)
		if item, ok := extractCachedUIElement(el); ok {
			return []UIElement{item}, nil
		}
		return []UIElement{}, nil
	}

	if req.hasPoint {
		var el *comObject
		hr, _, _ := syscall.SyscallN(
			s.uia.vtbl[vtblUIAElementFromPointBuildCache],
			uintptr(unsafe.Pointer(s.uia)),
			packWinPoint(req.pointX, req.pointY),
			uintptr(unsafe.Pointer(s.cacheReq)),
			uintptr(unsafe.Pointer(&el)),
		)
		if hrFailed(hr) || el == nil {
			return []UIElement{}, nil
		}
		defer comRelease(el)
		if item, ok := extractCachedUIElement(el); ok {
			return []UIElement{item}, nil
		}
		return []UIElement{}, nil
	}

	var root *comObject
	hr, _, _ := syscall.SyscallN(
		s.uia.vtbl[vtblUIAElementFromHandle],
		uintptr(unsafe.Pointer(s.uia)),
		req.hwnd,
		uintptr(unsafe.Pointer(&root)),
	)
	if hrFailed(hr) || root == nil {
		return []UIElement{}, nil
	}
	defer comRelease(root)

	cond := s.notOffscreen
	if req.interactiveOnly {
		cond = s.interactiveCond
	}

	var arr *comObject
	hr, _, _ = syscall.SyscallN(
		root.vtbl[vtblElemFindAllBuildCache],
		uintptr(unsafe.Pointer(root)),
		uiaTreeScopeDescendants,
		uintptr(unsafe.Pointer(cond)),
		uintptr(unsafe.Pointer(s.cacheReq)),
		uintptr(unsafe.Pointer(&arr)),
	)
	if hrFailed(hr) || arr == nil {
		return []UIElement{}, nil
	}
	defer comRelease(arr)

	var length int32
	hr, _, _ = syscall.SyscallN(arr.vtbl[vtblArrGetLength], uintptr(unsafe.Pointer(arr)), uintptr(unsafe.Pointer(&length)))
	if hrFailed(hr) || length <= 0 {
		return []UIElement{}, nil
	}

	qNorm := normalizeUIAQuery(req.query)
	capHint := int(length)
	if capHint > req.maxElements {
		capHint = req.maxElements
	}
	results := make([]UIElement, 0, capHint)

	for i := int32(0); i < length && len(results) < req.maxElements; i++ {
		var el *comObject
		hr, _, _ = syscall.SyscallN(arr.vtbl[vtblArrGetElement], uintptr(unsafe.Pointer(arr)), uintptr(i), uintptr(unsafe.Pointer(&el)))
		if hrFailed(hr) || el == nil {
			continue
		}

		var rect winRect
		hrRect, _, _ := syscall.SyscallN(el.vtbl[vtblElemGetCachedBoundingRect], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&rect)))
		w := int(rect.Right - rect.Left)
		h := int(rect.Bottom - rect.Top)
		if hrFailed(hrRect) || w <= 1 || h <= 1 {
			comRelease(el)
			continue
		}

		if qNorm != "" {
			var nameBSTR *uint16
			_, _, _ = syscall.SyscallN(el.vtbl[vtblElemGetCachedName], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&nameBSTR)))
			name := cleanUIAText(readAndFreeBSTR(nameBSTR))
			if !strings.Contains(normalizeUIAQuery(name), qNorm) {
				var aidBSTR *uint16
				_, _, _ = syscall.SyscallN(el.vtbl[vtblElemGetCachedAutomationID], uintptr(unsafe.Pointer(el)), uintptr(unsafe.Pointer(&aidBSTR)))
				aid := cleanUIAText(readAndFreeBSTR(aidBSTR))
				if !strings.Contains(normalizeUIAQuery(aid), qNorm) {
					comRelease(el)
					continue
				}
			}
		}

		item, ok := extractCachedUIElement(el)
		comRelease(el)
		if !ok {
			continue
		}
		if qNorm == "" && !req.interactiveOnly && item.Name == "" && item.AutomationID == "" {
			continue
		}
		results = append(results, item)
	}
	return results, nil
}

func (s *comUIASession) findLiveElement(hwnd uintptr, req UIActionRequest) (*comObject, UIElement, error) {
	if req.HasPoint {
		var el *comObject
		hr, _, _ := syscall.SyscallN(
			s.uia.vtbl[vtblUIAElementFromPointBuildCache],
			uintptr(unsafe.Pointer(s.uia)),
			packWinPoint(req.PointX, req.PointY),
			uintptr(unsafe.Pointer(s.cacheReqFull)),
			uintptr(unsafe.Pointer(&el)),
		)
		if hrFailed(hr) || el == nil {
			return nil, UIElement{}, fmt.Errorf("no UI element found at (%d, %d)", req.PointX, req.PointY)
		}
		info, ok := extractCachedUIElement(el)
		if !ok {
			comRelease(el)
			return nil, UIElement{}, fmt.Errorf("element at (%d, %d) has invalid bounds", req.PointX, req.PointY)
		}
		return el, info, nil
	}

	target := normalizeUIAQuery(req.Name)
	if target == "" {
		return nil, UIElement{}, errors.New("either name or point coordinates are required")
	}
	ctype := strings.ToLower(strings.TrimSpace(req.ControlType))

	var root *comObject
	hr, _, _ := syscall.SyscallN(
		s.uia.vtbl[vtblUIAElementFromHandle],
		uintptr(unsafe.Pointer(s.uia)),
		hwnd,
		uintptr(unsafe.Pointer(&root)),
	)
	if hrFailed(hr) || root == nil {
		return nil, UIElement{}, fmt.Errorf("could not open UIA root for window %d", hwnd)
	}
	defer comRelease(root)

	for _, cond := range []*comObject{s.interactiveCond, s.notOffscreen} {
		var arr *comObject
		hr, _, _ = syscall.SyscallN(
			root.vtbl[vtblElemFindAllBuildCache],
			uintptr(unsafe.Pointer(root)),
			uiaTreeScopeDescendants,
			uintptr(unsafe.Pointer(cond)),
			uintptr(unsafe.Pointer(s.cacheReqFull)),
			uintptr(unsafe.Pointer(&arr)),
		)
		if hrFailed(hr) || arr == nil {
			continue
		}

		var length int32
		hr, _, _ = syscall.SyscallN(arr.vtbl[vtblArrGetLength], uintptr(unsafe.Pointer(arr)), uintptr(unsafe.Pointer(&length)))
		if hrFailed(hr) || length <= 0 {
			comRelease(arr)
			continue
		}

		bestScore := -1
		var bestObj *comObject
		var bestInfo UIElement

		for i := int32(0); i < length; i++ {
			var el *comObject
			hr, _, _ = syscall.SyscallN(arr.vtbl[vtblArrGetElement], uintptr(unsafe.Pointer(arr)), uintptr(i), uintptr(unsafe.Pointer(&el)))
			if hrFailed(hr) || el == nil {
				continue
			}
			info, ok := extractCachedUIElement(el)
			if !ok {
				comRelease(el)
				continue
			}
			if ctype != "" && !strings.EqualFold(info.ControlType, ctype) {
				comRelease(el)
				continue
			}
			nNorm := normalizeUIAQuery(info.Name)
			aNorm := normalizeUIAQuery(info.AutomationID)
			if !strings.Contains(nNorm, target) && !strings.Contains(aNorm, target) {
				comRelease(el)
				continue
			}
			score := 10
			if nNorm == target || aNorm == target {
				score = 100
			} else if strings.HasPrefix(nNorm, target) || strings.HasPrefix(aNorm, target) {
				score = 50
			}
			if info.Enabled {
				score += 20
			}
			if score > bestScore {
				comRelease(bestObj)
				bestScore = score
				bestObj = el
				bestInfo = info
			} else {
				comRelease(el)
			}
		}
		comRelease(arr)
		if bestObj != nil {
			return bestObj, bestInfo, nil
		}
	}
	return nil, UIElement{}, fmt.Errorf("no UI element found matching %q", req.Name)
}

func getCurrentPatternAs(el *comObject, patternID int32, iid *windows.GUID) (*comObject, error) {
	var pat *comObject
	hr, _, _ := syscall.SyscallN(
		el.vtbl[vtblElemGetCurrentPatternAs],
		uintptr(unsafe.Pointer(el)),
		uintptr(patternID),
		uintptr(unsafe.Pointer(iid)),
		uintptr(unsafe.Pointer(&pat)),
	)
	if hrFailed(hr) || pat == nil {
		return nil, fmt.Errorf("element does not support pattern %d (hr=0x%X)", patternID, uint32(hr))
	}
	return pat, nil
}

func (s *comUIASession) performAction(hwnd uintptr, req UIActionRequest) (*UIActionResult, error) {
	act := strings.ToLower(strings.TrimSpace(req.Action))
	if act == "" {
		act = "invoke"
	}

	el, info, err := s.findLiveElement(hwnd, req)
	if err != nil {
		return nil, err
	}
	defer comRelease(el)

	res := &UIActionResult{
		Element: info,
		Action:  act,
		Method:  "uia_pattern",
	}

	switch act {
	case "focus":
		hr, _, _ := syscall.SyscallN(el.vtbl[vtblElemSetFocus], uintptr(unsafe.Pointer(el)))
		if hrFailed(hr) {
			return nil, fmt.Errorf("SetFocus failed: 0x%X", uint32(hr))
		}
		return res, nil

	case "invoke":
		pat, err := getCurrentPatternAs(el, uiaPatternInvoke, &iidUIAInvokePattern)
		if err != nil {
			return nil, err
		}
		defer comRelease(pat)
		hr, _, _ := syscall.SyscallN(pat.vtbl[vtblInvokePatternInvoke], uintptr(unsafe.Pointer(pat)))
		if hrFailed(hr) {
			return nil, fmt.Errorf("InvokePattern.Invoke failed: 0x%X", uint32(hr))
		}
		return res, nil

	case "set_value":
		pat, err := getCurrentPatternAs(el, uiaPatternValue, &iidUIAValuePattern)
		if err != nil {
			return nil, err
		}
		defer comRelease(pat)
		bstr, err := allocBSTR(req.Value)
		if err != nil {
			return nil, err
		}
		defer procSysFreeString.Call(bstr)
		hr, _, _ := syscall.SyscallN(pat.vtbl[vtblValuePatternSetValue], uintptr(unsafe.Pointer(pat)), bstr)
		if hrFailed(hr) {
			return nil, fmt.Errorf("ValuePattern.SetValue failed: 0x%X", uint32(hr))
		}
		res.Value = req.Value
		return res, nil

	case "toggle":
		pat, err := getCurrentPatternAs(el, uiaPatternToggle, &iidUIATogglePattern)
		if err != nil {
			return nil, err
		}
		defer comRelease(pat)
		hr, _, _ := syscall.SyscallN(pat.vtbl[vtblTogglePatternToggle], uintptr(unsafe.Pointer(pat)))
		if hrFailed(hr) {
			return nil, fmt.Errorf("TogglePattern.Toggle failed: 0x%X", uint32(hr))
		}
		var newState int32
		if hr2, _, _ := syscall.SyscallN(pat.vtbl[vtblTogglePatternGetCurrentState], uintptr(unsafe.Pointer(pat)), uintptr(unsafe.Pointer(&newState))); !hrFailed(hr2) {
			res.ToggleState = toggleStateName(newState)
		}
		return res, nil

	case "select":
		pat, err := getCurrentPatternAs(el, uiaPatternSelectionItem, &iidUIASelectionItemPattern)
		if err != nil {
			return nil, err
		}
		defer comRelease(pat)
		hr, _, _ := syscall.SyscallN(pat.vtbl[vtblSelectionItemPatternSelect], uintptr(unsafe.Pointer(pat)))
		if hrFailed(hr) {
			return nil, fmt.Errorf("SelectionItemPattern.Select failed: 0x%X", uint32(hr))
		}
		return res, nil

	case "expand":
		pat, err := getCurrentPatternAs(el, uiaPatternExpandCollapse, &iidUIAExpandCollapsePattern)
		if err != nil {
			return nil, err
		}
		defer comRelease(pat)
		hr, _, _ := syscall.SyscallN(pat.vtbl[vtblExpandCollapsePatternExpand], uintptr(unsafe.Pointer(pat)))
		if hrFailed(hr) {
			return nil, fmt.Errorf("ExpandCollapsePattern.Expand failed: 0x%X", uint32(hr))
		}
		return res, nil

	case "collapse":
		pat, err := getCurrentPatternAs(el, uiaPatternExpandCollapse, &iidUIAExpandCollapsePattern)
		if err != nil {
			return nil, err
		}
		defer comRelease(pat)
		hr, _, _ := syscall.SyscallN(pat.vtbl[vtblExpandCollapsePatternCollapse], uintptr(unsafe.Pointer(pat)))
		if hrFailed(hr) {
			return nil, fmt.Errorf("ExpandCollapsePattern.Collapse failed: 0x%X", uint32(hr))
		}
		return res, nil

	case "scroll_into_view":
		pat, err := getCurrentPatternAs(el, uiaPatternScrollItem, &iidUIAScrollItemPattern)
		if err != nil {
			return nil, err
		}
		defer comRelease(pat)
		hr, _, _ := syscall.SyscallN(pat.vtbl[vtblScrollItemPatternScrollIntoView], uintptr(unsafe.Pointer(pat)))
		if hrFailed(hr) {
			return nil, fmt.Errorf("ScrollItemPattern.ScrollIntoView failed: 0x%X", uint32(hr))
		}
		return res, nil

	default:
		return nil, fmt.Errorf("unsupported ui_action %q (use invoke, set_value, toggle, select, expand, collapse, focus, or scroll_into_view)", req.Action)
	}
}

func (w *comUIAWorker) runLoop(reqCh <-chan comUIAReq, stopCh <-chan struct{}, doneCh chan<- struct{}, readyCh chan<- error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(doneCh)

	hr, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded)
	if hrFailed(hr) {
		readyCh <- fmt.Errorf("CoInitializeEx(MTA) failed: 0x%X", uint32(hr))
		return
	}
	defer procCoUninitialize.Call()

	sess, err := initCOMUIASession()
	if err != nil {
		readyCh <- err
		return
	}
	defer sess.release()

	readyCh <- nil

	for {
		select {
		case <-stopCh:
			return
		case req := <-reqCh:
			switch req.kind {
			case comUIAReqAction:
				actRes, aErr := sess.performAction(req.hwnd, req.actionReq)
				req.resCh <- comUIARes{actionRes: actRes, err: aErr}
			case comUIAReqReadText:
				txt, method, tErr := sess.readText(req.hwnd, req.explicitTarget, req.selectionOnly, req.maxChars)
				req.resCh <- comUIARes{text: txt, textMethod: method, err: tErr}
			default:
				elems, qErr := sess.inspect(req)
				req.resCh <- comUIARes{elems: elems, err: qErr}
			}
		}
	}
}
