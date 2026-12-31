package mtp

// Numbers from the Media Transfer Protocol specification, revision 1.1 (USB-IF, 2011).

// Operations, appendix D and E.
const (
	OpGetDeviceInfo           = 0x1001
	OpOpenSession             = 0x1002
	OpCloseSession            = 0x1003
	OpGetStorageIDs           = 0x1004
	OpGetStorageInfo          = 0x1005
	OpGetNumObjects           = 0x1006
	OpGetObjectHandles        = 0x1007
	OpGetObjectInfo           = 0x1008
	OpGetObject               = 0x1009
	OpDeleteObject            = 0x100B
	OpSendObjectInfo          = 0x100C
	OpSendObject              = 0x100D
	OpResetDevice             = 0x1010
	OpGetDevicePropDesc       = 0x1014
	OpGetDevicePropValue      = 0x1015
	OpSetDevicePropValue      = 0x1016
	OpMoveObject              = 0x1019
	OpCopyObject              = 0x101A
	OpGetPartialObject        = 0x101B
	OpGetObjectPropsSupported = 0x9801
	OpGetObjectPropDesc       = 0x9802
	OpGetObjectPropValue      = 0x9803
	OpSetObjectPropValue      = 0x9804
	OpGetObjectPropList       = 0x9805
	OpSetObjectPropList       = 0x9806
	OpSendObjectPropList      = 0x9808
	OpGetObjectReferences     = 0x9810
)

// The "android.com" extension: reading above 4 GB, and changing a file in place.
const (
	OpGetPartialObject64 = 0x95C1
	OpSendPartialObject  = 0x95C2
	OpTruncateObject     = 0x95C3
	OpBeginEditObject    = 0x95C4
	OpEndEditObject      = 0x95C5
)

// Responses, appendix F.
const (
	OK                         = 0x2001
	GeneralError               = 0x2002
	SessionNotOpen             = 0x2003
	OperationNotSupported      = 0x2005
	ParameterNotSupported      = 0x2006
	IncompleteTransfer         = 0x2007
	InvalidStorageID           = 0x2008
	InvalidObjectHandle        = 0x2009
	DevicePropNotSupported     = 0x200A
	StoreFull                  = 0x200C
	StoreReadOnly              = 0x200E
	AccessDenied               = 0x200F
	PartialDeletion            = 0x2012
	StoreNotAvailable          = 0x2013
	NoValidObjectInfo          = 0x2015
	InvalidParentObject        = 0x201A
	InvalidDevicePropFormat    = 0x201B
	InvalidParameter           = 0x201D
	SessionAlreadyOpen         = 0x201E
	InvalidObjectPropCode      = 0xA801
	InvalidObjectPropFormat    = 0xA802
	InvalidObjectPropValue     = 0xA803
	InvalidDataset             = 0xA806
	SpecificationByGroupUnsupp = 0xA807
	SpecificationByDepthUnsupp = 0xA808
	ObjectPropNotSupported     = 0xA80A
)

// Events, appendix G.
const (
	EventCancelTransaction = 0x4001
	EventObjectAdded       = 0x4002
	EventObjectRemoved     = 0x4003
	EventObjectInfoChanged = 0x4007
)

// Data types, 3.2.1.
const (
	typeU16  = 0x0004
	typeU32  = 0x0006
	typeU64  = 0x0008
	typeU128 = 0x000A
	typeStr  = 0xFFFF
)

// Object properties, appendix B.
const (
	propStorageID     = 0xDC01
	propFormat        = 0xDC02
	propProtection    = 0xDC03
	propSize          = 0xDC04
	propFileName      = 0xDC07
	propDateModified  = 0xDC09
	propParent        = 0xDC0B
	propPersistentUID = 0xDC41
	propName          = 0xDC44
)

// Device properties, appendix C.
const (
	devSyncPartner  = 0xD401
	devFriendlyName = 0xD402
)

const (
	formatUndefined = 0x3000
	formatFolder    = 0x3001
	all             = 0xFFFFFFFF // every object, every storage, or the root of a storage
)

// Object formats by the end of the file name, appendix A.
var formats = map[string]uint16{
	".txt": 0x3004, ".htm": 0x3005, ".html": 0x3005, ".aif": 0x3007, ".aiff": 0x3007, ".wav": 0x3008,
	".mp3": 0x3009, ".avi": 0x300A, ".mpg": 0x300B, ".mpeg": 0x300B, ".asf": 0x300C,
	".jpg": 0x3801, ".jpeg": 0x3801, ".bmp": 0x3804, ".gif": 0x3807, ".png": 0x380B, ".tif": 0x380D, ".tiff": 0x380D,
	".wma": 0xB901, ".ogg": 0xB902, ".oga": 0xB902, ".aac": 0xB903, ".flac": 0xB906,
	".wmv": 0xB981, ".mp4": 0xB982, ".m4a": 0xB982, ".mp2": 0xB983, ".3gp": 0xB984,
	".wpl": 0xBA10, ".m3u": 0xBA11, ".m3u8": 0xBA11, ".pls": 0xBA14, ".xml": 0xBA82,
}
